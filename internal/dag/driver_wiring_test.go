package dag

import (
	"bytes"
	"context"
	"debug/macho"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestMSanPlumbingAndValidation(t *testing.T) {
	if err := validateBuildConfig(build.Config{MSan: true}); err != nil {
		t.Fatalf("validateBuildConfig(MSan) unexpected error: %v", err)
	}
	if err := validateBuildConfig(build.Config{MSan: true, ASan: true}); err == nil || !strings.Contains(err.Error(), "-msan") {
		t.Fatalf("validateBuildConfig(MSan+ASan) = %v, want error", err)
	}
	if err := validateBuildConfig(build.Config{MSan: true, Race: true}); err == nil || !strings.Contains(err.Error(), "-msan") {
		t.Fatalf("validateBuildConfig(MSan+Race) = %v, want error", err)
	}
	if err := validateBuildConfig(build.Config{PthreadStackSize: -1}); err == nil || !strings.Contains(err.Error(), "-pthread-stack-size") {
		t.Fatalf("validateBuildConfig(negative stack) = %v, want error", err)
	}

	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	sanSpec := applySanitizerCFlags(linSpec, build.Config{MSan: true})
	if !slices.Contains(sanSpec.CFlags, "-fsanitize=memory") {
		t.Fatalf("applySanitizerCFlags(MSan) missing -fsanitize=memory: %v", sanSpec.CFlags)
	}

	dPlain := computeCodegenConfigDigest(linSpec, build.Config{}, "precise", coro.ModeStackless)
	dMSan := computeCodegenConfigDigest(linSpec, build.Config{MSan: true}, "precise", coro.ModeStackless)
	if dPlain == dMSan {
		t.Fatal("computeCodegenConfigDigest must distinguish MSan")
	}

	beOpts := makeBackendOptions(linSpec, build.Config{MSan: true}, false, true, false)
	if !beOpts.MSan {
		t.Fatal("makeBackendOptions did not propagate MSan")
	}

	cgu := lir.NewCGU("msan.test", 8)
	tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.foo",
		Sig:     lir.FuncSig{CallConv: lir.CCGo},
		Linkage: lir.LinkExternal,
		Vis:     lir.VisDefault,
	})
	fn.NewBlock().Set(lir.BlockRet, nil, nil)
	_ = tyVoid
	cgu.Hash = cgu.ComputeHash()
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: linSpec, EmitIR: true, MSan: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR(MSan): %v", err)
	}
	if !strings.Contains(ir, "sanitize_memory") {
		t.Fatalf("expected sanitize_memory attribute in LLVM IR:\n%s", ir)
	}

	plan, err := linker.PlanLink(linker.Config{
		Target: linSpec,
		Output: "app",
		Inputs: []linker.Input{{Path: "a.o"}},
		MSan:   true,
	})
	if err != nil {
		t.Fatalf("PlanLink(linux MSan): %v", err)
	}
	if !slices.Contains(plan.Args, "-fsanitize=memory") {
		t.Fatalf("linux MSan link plan missing -fsanitize=memory: %v", plan.Args)
	}

	darwinSpec, _ := target.Resolve("darwin", "arm64", "")
	if _, err := linker.PlanLink(linker.Config{
		Target: darwinSpec,
		Output: "app",
		Inputs: []linker.Input{{Path: "a.o"}},
		MSan:   true,
	}); err == nil || !strings.Contains(err.Error(), "MSan") {
		t.Fatalf("expected Darwin MSan rejection, got %v", err)
	}
}

func TestDebugArtifactCompressDWARFAndWasmStackLinkPlan(t *testing.T) {
	linSpec, _ := target.Resolve("linux", "amd64", "")
	darwinSpec, _ := target.Resolve("darwin", "arm64", "")
	wasiSpec := &target.Spec{Name: "wasi", GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasip1"}
	wasiSpec.Finalize()

	if !effectiveLinkCompressDWARF(linSpec, build.Config{}, true) {
		t.Fatal("default native Linux ELF build with DWARF should compress DWARF")
	}
	if effectiveLinkCompressDWARF(linSpec, build.Config{CompressDWARF: false, CompressDWARFSet: true}, true) {
		t.Fatal("-compressdwarf=false must disable Linux ELF linker DWARF compression")
	}
	if effectiveLinkCompressDWARF(darwinSpec, build.Config{CompressDWARF: true, CompressDWARFSet: true}, true) {
		t.Fatal("Darwin linker does not emit ELF --compress-debug-sections")
	}

	planCompressed, err := linker.PlanLink(linker.Config{
		Target:        linSpec,
		Output:        "app",
		Inputs:        []linker.Input{{Path: "a.o"}},
		CompressDWARF: true,
	})
	if err != nil {
		t.Fatalf("PlanLink(CompressDWARF): %v", err)
	}
	if !slices.Contains(planCompressed.Args, "-Wl,--compress-debug-sections=zlib") {
		t.Fatalf("expected -Wl,--compress-debug-sections=zlib in %v", planCompressed.Args)
	}

	planDisabled, err := linker.PlanLink(linker.Config{
		Target:        linSpec,
		Output:        "app",
		Inputs:        []linker.Input{{Path: "a.o"}},
		CompressDWARF: false,
	})
	if err != nil {
		t.Fatalf("PlanLink(!CompressDWARF): %v", err)
	}
	if slices.Contains(planDisabled.Args, "-Wl,--compress-debug-sections=zlib") {
		t.Fatalf("unexpected --compress-debug-sections=zlib when disabled: %v", planDisabled.Args)
	}

	wasmPlan, err := linker.PlanLink(linker.Config{
		Target:           wasiSpec,
		Output:           "app.wasm",
		Inputs:           []linker.Input{{Path: "a.o"}},
		PthreadStackSize: 1 << 20,
	})
	if err != nil {
		t.Fatalf("PlanLink(wasm stack): %v", err)
	}
	if !slices.Contains(wasmPlan.Args, "stack-size=1048576") {
		t.Fatalf("wasm PlanLink missing stack-size=1048576: %v", wasmPlan.Args)
	}
}

func TestEntryMainPCLNLoadAndWorkerStackIR(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	cgu, err := buildEntryMainCGUWithOpts(spec, []string{"runtime.init", "main.init"}, "main.main", entryMainOpts{
		pclnLoadPolicy:  encodePCLNLoadPolicy(build.PCLNLoadRequired),
		workerStackSize: 4 << 20,
	})
	if err != nil {
		t.Fatalf("buildEntryMainCGUWithOpts: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	idxStack := strings.Index(ir, `call void @"runtime.rtSetWorkerStackSize"(i64 4194304`)
	idxRtInit := strings.Index(ir, `call void @"runtime.init"(`)
	idxPCLN := strings.Index(ir, `call void @"runtime.rtInitPCLNLoad"(i32 1`)
	idxMainInit := strings.Index(ir, `call void @"main.init"(`)
	if idxStack < 0 || idxRtInit < 0 || idxPCLN < 0 || idxMainInit < 0 {
		t.Fatalf("missing expected entry startup calls:\n%s", ir)
	}
	if !(idxStack < idxRtInit && idxRtInit < idxPCLN && idxPCLN < idxMainInit) {
		t.Fatalf("unexpected startup call order (stack=%d rtInit=%d pcln=%d mainInit=%d):\n%s",
			idxStack, idxRtInit, idxPCLN, idxMainInit, ir)
	}

	bgCGU, err := buildEntryMainCGUWithOpts(spec, []string{"runtime.init"}, "main.main", entryMainOpts{
		pclnLoadPolicy: encodePCLNLoadPolicy(build.PCLNLoadBackground),
	})
	if err != nil {
		t.Fatalf("buildEntryMainCGUWithOpts(background): %v", err)
	}
	bgIR, err := llvm.EmitIR(bgCGU, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR(background): %v", err)
	}
	if !strings.Contains(bgIR, `call void @"runtime.rtInitPCLNBackground"(ptr @"runtime.rtPCLNBackgroundPreload"`) {
		t.Fatalf("expected runtime.rtInitPCLNBackground call with raw func ptr:\n%s", bgIR)
	}
}

func TestResolveNativeToolchainPartialOverlay(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Skipf("llvm backend unavailable: %v", err)
	}
	drv, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		_ = be.Close()
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	base, err := drv.resolveNativeToolchain(build.Config{}, spec, drv.diskCache.Dir())
	if err != nil {
		t.Skipf("host native toolchain unavailable: %v", err)
	}
	wantSysroot := filepath.Join(t.TempDir(), "sysroot")
	merged, err := drv.resolveNativeToolchain(build.Config{
		Toolchain: &toolchain.Set{
			Native: &toolchain.NativeToolchain{
				SDKPath:  wantSysroot,
				EspClang: "/opt/esp-clang/bin/clang",
			},
		},
	}, spec, drv.diskCache.Dir())
	if err != nil {
		t.Fatalf("resolveNativeToolchain(overlay): %v", err)
	}
	if merged.SDKPath != wantSysroot || merged.EspClang != "/opt/esp-clang/bin/clang" {
		t.Fatalf("overlay not applied: %+v", merged)
	}
	if merged.Clang != base.Clang || merged.Linker != base.Linker {
		t.Fatalf("base clang/linker lost after overlay: got (%q,%q) want (%q,%q)",
			merged.Clang, merged.Linker, base.Clang, base.Linker)
	}
}

func TestE2EPCLNLoadPoliciesAndPthreadStackSize(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("external PCLN runtime load test requires darwin or linux")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("external PCLN runtime load test requires amd64 or arm64")
	}
	drv, _, _, _ := sharedPkgDriver(t, true)

	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/pclnload\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := `package main

import (
	"fmt"
	"runtime"
	"strings"
)

func main() {
	done := make(chan string, 1)
	go func() {
		_, f, l, ok := runtime.Caller(0)
		done <- fmt.Sprintf("%v:%v:%d", ok, strings.HasSuffix(f, "main.go"), l)
	}()
	fmt.Println(<-done)
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	buildBin := func(name string, load build.PCLNLoadPolicy, stackSize int64) string {
		t.Helper()
		outPath := filepath.Join(t.TempDir(), name)
		_, err := drv.Build(context.Background(), build.Config{
			Dir:              modDir,
			OutputPath:       outPath,
			OptLevel:         build.OptO1,
			LDFlags:          []string{"-s -w"},
			PCLNMode:         build.PCLNExternal,
			PCLNLoad:         load,
			PthreadStackSize: stackSize,
		}, ".")
		if err != nil {
			t.Fatalf("Build(%s, load=%s): %v", name, load, err)
		}
		if _, err := os.Stat(outPath + ".pclntab"); err != nil {
			t.Fatalf("missing sidecar %s.pclntab: %v", outPath, err)
		}
		return outPath
	}

	// 1. required: succeeds when sidecar exists, aborts fatally when removed.
	t.Run("required", func(t *testing.T) {
		t.Parallel()
		reqBin := buildBin("app_req", build.PCLNLoadRequired, 4<<20)
		out, err := exec.Command(reqBin).CombinedOutput()
		if err != nil {
			t.Fatalf("required with sidecar failed: %v\n%s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "true:true:12" {
			t.Fatalf("required output = %q, want %q", got, "true:true:12")
		}
		if err := os.Remove(reqBin + ".pclntab"); err != nil {
			t.Fatal(err)
		}
		outMissing, errMissing := exec.Command(reqBin).CombinedOutput()
		if errMissing == nil {
			t.Fatalf("required without sidecar unexpectedly succeeded: %s", outMissing)
		}
		if !strings.Contains(string(outMissing), "failed to load required external pclntab") {
			t.Fatalf("required missing sidecar stderr = %q, want fatal message", outMissing)
		}
	})

	// 2. background: resolves with sidecar present and soft-fails when removed.
	t.Run("background", func(t *testing.T) {
		t.Parallel()
		bgBin := buildBin("app_bg", build.PCLNLoadBackground, 0)
		out, err := exec.Command(bgBin).CombinedOutput()
		if err != nil {
			t.Fatalf("background with sidecar failed: %v\n%s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "true:true:12" {
			t.Fatalf("background output = %q, want %q", got, "true:true:12")
		}
		if err := os.Remove(bgBin + ".pclntab"); err != nil {
			t.Fatal(err)
		}
		outNoSide, errNoSide := exec.Command(bgBin).CombinedOutput()
		if errNoSide != nil {
			t.Fatalf("background without sidecar must soft-fail, got error %v: %s", errNoSide, outNoSide)
		}
		if got := strings.TrimSpace(string(outNoSide)); got != "true:false:0" {
			t.Fatalf("background without sidecar output = %q, want %q", got, "true:false:0")
		}
	})

	// 3. none: sidecar exists on disk, but runtime never loads it.
	t.Run("none", func(t *testing.T) {
		t.Parallel()
		noneBin := buildBin("app_none", build.PCLNLoadNone, 0)
		out, err := exec.Command(noneBin).CombinedOutput()
		if err != nil {
			t.Fatalf("none with sidecar failed: %v\n%s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "true:false:0" {
			t.Fatalf("none output = %q, want %q", got, "true:false:0")
		}
	})
}

func TestDisableShrinkWrapWiringAndCacheKey(t *testing.T) {
	t.Parallel()
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxSpec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	plainSum := &goir.RawSummary{
		PkgPath: "example.com/plain",
		Funcs:   []goir.FuncSummary{{Sym: "example.com/plain.main"}},
		Reach:   &goir.ReachSummary{},
	}
	faultSum := &goir.RawSummary{
		PkgPath: "example.com/fault",
		Funcs: []goir.FuncSummary{{
			Sym:         "example.com/fault.main",
			DirectCalls: []string{"runtime/debug.SetPanicOnFault"},
		}},
		Reach: &goir.ReachSummary{Imports: []string{"runtime/debug"}},
	}
	factsPlain := ipa.Analyze([]*goir.RawSummary{plainSum}, ipa.PlanOptions{EntryID: "example.com/plain"})
	factsFault := ipa.Analyze([]*goir.RawSummary{faultSum}, ipa.PlanOptions{EntryID: "example.com/fault"})
	if factsPlain.HasPanicOnFault() || !factsFault.HasPanicOnFault() {
		t.Fatalf("unexpected HasPanicOnFault: plain=%v fault=%v", factsPlain.HasPanicOnFault(), factsFault.HasPanicOnFault())
	}

	if !shouldDisableShrinkWrap(&preparedBuild{spec: darwinSpec, facts: factsFault}) {
		t.Fatal("shouldDisableShrinkWrap must be true on Darwin when HasPanicOnFault=true")
	}
	if shouldDisableShrinkWrap(&preparedBuild{spec: darwinSpec, facts: factsPlain}) {
		t.Fatal("shouldDisableShrinkWrap must be false on Darwin when HasPanicOnFault=false")
	}
	if shouldDisableShrinkWrap(&preparedBuild{spec: linuxSpec, facts: factsFault}) {
		t.Fatal("shouldDisableShrinkWrap must be false on Linux even when HasPanicOnFault=true")
	}

	baseCfg := computeCodegenConfigDigest(darwinSpec, build.Config{OptLevel: build.OptO2}, "precise", coro.ModeStackless)
	if mixCodegenDisableShrinkWrap(baseCfg, true) == mixCodegenDisableShrinkWrap(baseCfg, false) {
		t.Fatal("mixCodegenDisableShrinkWrap must change cache digest when DisableShrinkWrap flips")
	}
	if mixCodegenFaultOpts(baseCfg, false, true) == mixCodegenFaultOpts(baseCfg, false, false) {
		t.Fatal("mixCodegenFaultOpts must change cache digest when AsyncUnwind flips")
	}
	if !shouldEnableAsyncUnwind(&preparedBuild{spec: linuxSpec, facts: factsFault}) || shouldEnableAsyncUnwind(&preparedBuild{spec: linuxSpec, facts: factsPlain}) {
		t.Fatal("shouldEnableAsyncUnwind must track facts.HasPanicOnFault() on Linux too")
	}

	// Darwin c-archive + LTO + DisableShrinkWrap must disable LTO so the archive
	// contains shrink-wrap-safe native .o files rather than bitcode.
	if effectiveLTOForShrinkWrap(build.Config{Mode: build.ModeCArchive, LTO: "thin"}, true, true) {
		t.Fatal("Darwin c-archive + HasPanicOnFault must disable LTO")
	}
	if !effectiveLTOForShrinkWrap(build.Config{Mode: build.ModeExe, LTO: "thin"}, true, true) {
		t.Fatal("Darwin exe + HasPanicOnFault must keep LTO enabled")
	}
	if !effectiveLTOForShrinkWrap(build.Config{Mode: build.ModeCArchive, LTO: "thin"}, true, false) {
		t.Fatal("c-archive without DisableShrinkWrap must keep LTO enabled")
	}
	if effectiveLinkerLTOMode(build.Config{LTO: "thin"}, false) != linker.LTOOff {
		t.Fatal("effectiveLinkerLTOMode(_, false) must be LTOOff")
	}

	// Native/CGo companion shrink-wrap & -fno-lto flags + cache key separation.
	if !shouldForceNativeNoLTO(false, true) {
		t.Fatal("shouldForceNativeNoLTO(ltoEnabled=false, disableShrinkWrap=true) must be true (covers both exe with LTO off and c-archive)")
	}
	if shouldForceNativeNoLTO(true, true) || shouldForceNativeNoLTO(false, false) {
		t.Fatal("shouldForceNativeNoLTO unexpectedly true when LTO is active or DisableShrinkWrap is false")
	}
	if got := nativeDisableShrinkWrapFlags("helper.c", true, false); !slices.Equal(got, []string{"-mllvm", "-enable-shrink-wrap=false"}) {
		t.Fatalf("nativeDisableShrinkWrapFlags(helper.c, true, false) = %v", got)
	}
	if got := nativeDisableShrinkWrapFlags("helper.c", true, true); !slices.Equal(got, []string{"-fno-lto", "-mllvm", "-enable-shrink-wrap=false"}) {
		t.Fatalf("nativeDisableShrinkWrapFlags(helper.c, true, true) = %v", got)
	}
	if got := nativeDisableShrinkWrapFlags("helper.S", true, true); len(got) != 0 {
		t.Fatalf("nativeDisableShrinkWrapFlags(helper.S, true, true) = %v, want empty", got)
	}
	if got := nativeDisableShrinkWrapFlags("helper.c", false, false); len(got) != 0 {
		t.Fatalf("nativeDisableShrinkWrapFlags(helper.c, false, false) = %v, want empty", got)
	}
	cgoKeyBase := computeCgoPreambleCacheKey("clang", darwinSpec, nil, "example.com/p", &cgoPkgMeta{companionC: []byte("int x(void){return 1;}")}, false)
	if mixNativeShrinkWrapAndNoLTO(cgoKeyBase, true, false) == mixNativeShrinkWrapAndNoLTO(cgoKeyBase, false, false) {
		t.Fatal("CGo preamble cache key must differ when DisableShrinkWrap flips")
	}
	if mixNativeShrinkWrapAndNoLTO(cgoKeyBase, true, true) == mixNativeShrinkWrapAndNoLTO(cgoKeyBase, true, false) {
		t.Fatal("CGo preamble cache key must differ when forceNoLTO flips")
	}
	natKeyBase := computeNativeUnitCacheKey("clang", darwinSpec, nil, "example.com/p", "/tmp", "helper.c", []byte("int x(void){return 1;}"), [32]byte{}, nil, nil, false, false, false)
	if mixNativeShrinkWrapAndNoLTO(natKeyBase, true, false) == mixNativeShrinkWrapAndNoLTO(natKeyBase, false, false) {
		t.Fatal("sibling native object cache key must differ when DisableShrinkWrap flips")
	}
	if mixNativeShrinkWrapAndNoLTO(natKeyBase, true, true) == mixNativeShrinkWrapAndNoLTO(natKeyBase, true, false) {
		t.Fatal("sibling native object cache key must differ when forceNoLTO flips")
	}

	optsFault, err := pkgBackendOptions(backend.Options{Target: darwinSpec}, build.Config{}, &preparedBuild{spec: darwinSpec, facts: factsFault}, "example.com/fault")
	if err != nil || !optsFault.DisableShrinkWrap || !optsFault.AsyncUnwind {
		t.Fatalf("pkgBackendOptions(darwin, HasPanicOnFault) = (%+v, %v), want DisableShrinkWrap=true AsyncUnwind=true", optsFault, err)
	}
	optsLinFault, err := pkgBackendOptions(backend.Options{Target: linuxSpec}, build.Config{}, &preparedBuild{spec: linuxSpec, facts: factsFault}, "example.com/fault")
	if err != nil || optsLinFault.DisableShrinkWrap || !optsLinFault.AsyncUnwind {
		t.Fatalf("pkgBackendOptions(linux, HasPanicOnFault) = (%+v, %v), want DisableShrinkWrap=false AsyncUnwind=true", optsLinFault, err)
	}
	optsPlain, err := pkgBackendOptions(backend.Options{Target: darwinSpec}, build.Config{}, &preparedBuild{spec: darwinSpec, facts: factsPlain}, "example.com/plain")
	if err != nil || optsPlain.DisableShrinkWrap || optsPlain.AsyncUnwind {
		t.Fatalf("pkgBackendOptions(darwin, plain) = (%+v, %v), want DisableShrinkWrap=false AsyncUnwind=false", optsPlain, err)
	}

	// Production Driver.Build() end-to-end check on Darwin: verify ALL compiled
	// CGUs receive DisableShrinkWrap=true when SetPanicOnFault is reachable and
	// DisableShrinkWrap=false when it is unreachable.
	if runtime.GOOS != "darwin" {
		return
	}
	realBe, err := llvm.New(llvm.Config{CacheDir: sharedPkgCache(t)})
	if err != nil || realBe.ClangPath() == "" {
		return
	}
	t.Cleanup(func() { _ = realBe.Close() })

	runBuildCheck := func(t *testing.T, name, mainSrc string, mode build.BuildMode, lto string, wantDisable, wantBitcode bool) {
		t.Helper()
		rec := &shrinkWrapRecBackend{inner: realBe}
		drv, err := NewDriver(DriverConfig{Backend: rec, CacheDir: sharedPkgCache(t)})
		if err != nil {
			t.Fatalf("%s NewDriver: %v", name, err)
		}
		t.Cleanup(func() { _ = drv.Close() })
		modDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/"+name+"\n\ngo 1.24\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Include a unique per-tempdir symbol value so main always compiles
		// through rec even on warm shared caches while runtime hits cache.
		uniqueSrc := mainSrc + "\nvar swTestSalt = " + fmt.Sprintf("%q", filepath.Base(modDir)) + "\n"
		if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(uniqueSrc), 0o600); err != nil {
			t.Fatal(err)
		}
		outPath := filepath.Join(t.TempDir(), name)
		if mode == build.ModeCArchive {
			outPath += ".a"
		}
		_, err = drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: outPath,
			Target:     darwinSpec,
			Mode:       mode,
			OptLevel:   build.OptO2,
			LTO:        lto,
			GCProfile:  "precise",
			CoroMode:   "stackless",
			PCLNMode:   build.PCLNEmbedded,
		}, ".")
		if err != nil {
			t.Fatalf("%s Build: %v", name, err)
		}
		nTrue := rec.disableTrue.Load()
		nFalse := rec.disableFalse.Load()
		nBC := rec.emitBitcode.Load()
		if wantDisable && (nTrue == 0 || nFalse != 0) {
			t.Fatalf("%s Build: got DisableShrinkWrap true=%d false=%d, want all true", name, nTrue, nFalse)
		}
		if !wantDisable && (nFalse == 0 || nTrue != 0) {
			t.Fatalf("%s Build: got DisableShrinkWrap true=%d false=%d, want all false", name, nTrue, nFalse)
		}
		if !wantBitcode && nBC != 0 {
			t.Fatalf("%s Build: got EmitBitcode=%d, want 0 (LTO must be disabled)", name, nBC)
		}
	}

	cCode := "extern void cold_trap(void) __attribute__((noreturn, cold));\nunsigned char c_leaf_load(const unsigned char *p) { if (!p) cold_trap(); return *p; }\n"
	isFrameStore := func(w uint32) bool { return (w & 0xff407c1f) == 0xa900781d }

	t.Run("darwin_builds", func(t *testing.T) {
		t.Run("swplain", func(t *testing.T) {
			t.Parallel()
			runBuildCheck(t, "swplain", "package main\nfunc main() {}\n", build.ModeExe, "", false, false)
		})
		t.Run("swfault", func(t *testing.T) {
			t.Parallel()
			runBuildCheck(t, "swfault", "package main\nimport \"runtime/debug\"\nfunc main() { debug.SetPanicOnFault(true) }\n", build.ModeExe, "", true, false)
		})
		// Darwin c-archive + LTO + Spec.CFlags containing -flto=thin + sibling .c
		// must emit ONLY native Mach-O object members in the .a archive (never
		// LLVM bitcode), with shrink-wrap disabled on the native .c leaf too.
		t.Run("swcarch", func(t *testing.T) {
			t.Parallel()
			specCFlagsLTO := *darwinSpec
			specCFlagsLTO.CFlags = append(slices.Clone(darwinSpec.CFlags), "-flto=thin")
			rec := &shrinkWrapRecBackend{inner: realBe}
			drv, err := NewDriver(DriverConfig{Backend: rec, CacheDir: sharedPkgCache(t)})
			if err != nil {
				t.Fatalf("swcarch NewDriver: %v", err)
			}
			t.Cleanup(func() { _ = drv.Close() })
			modDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/swcarch\n\ngo 1.24\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			carchMain := "package main\nimport \"runtime/debug\"\nvar swTestSalt = " + fmt.Sprintf("%q", filepath.Base(modDir)) + "\nfunc main() { debug.SetPanicOnFault(true) }\n"
			if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(carchMain), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(modDir, "leaf.c"), []byte(cCode), 0o600); err != nil {
				t.Fatal(err)
			}
			arPath := filepath.Join(t.TempDir(), "libswcarch.a")
			_, err = drv.Build(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: arPath,
				Target:     &specCFlagsLTO,
				Mode:       build.ModeCArchive,
				OptLevel:   build.OptO2,
				LTO:        "thin",
				GCProfile:  "precise",
				CoroMode:   "stackless",
				PCLNMode:   build.PCLNEmbedded,
			}, ".")
			if err != nil {
				t.Fatalf("swcarch Build: %v", err)
			}
			if rec.disableTrue.Load() == 0 || rec.disableFalse.Load() != 0 || rec.emitBitcode.Load() != 0 {
				t.Fatalf("swcarch Build: disableTrue=%d disableFalse=%d emitBitcode=%d", rec.disableTrue.Load(), rec.disableFalse.Load(), rec.emitBitcode.Load())
			}
			// Inspect every .o member of libswcarch.a: ALL must be Mach-O (never bitcode),
			// and leaf.c's _c_leaf_load must start with stp x29, x30.
			arBytes, err := os.ReadFile(arPath)
			if err != nil {
				t.Fatalf("read archive: %v", err)
			}
			if !bytes.HasPrefix(arBytes, []byte("!<arch>\n")) {
				t.Fatalf("unexpected archive header in %s", arPath)
			}
			sawCLeaf := false
			objMembers := 0
			for pos := 8; pos+60 <= len(arBytes); {
				hdr := arBytes[pos : pos+60]
				if hdr[58] != '`' || hdr[59] != '\n' {
					t.Fatalf("malformed ar member header at %d", pos)
				}
				name := strings.TrimSpace(string(hdr[0:16]))
				szStr := strings.TrimSpace(string(hdr[48:58]))
				var msz int
				for _, ch := range szStr {
					if ch >= '0' && ch <= '9' {
						msz = msz*10 + int(ch-'0')
					}
				}
				dataStart := pos + 60
				dataEnd := dataStart + msz
				if dataEnd > len(arBytes) {
					t.Fatalf("ar member %q size %d out of bounds", name, msz)
				}
				member := arBytes[dataStart:dataEnd]
				if strings.HasPrefix(name, "#1/") {
					var nlen int
					for _, ch := range name[3:] {
						if ch >= '0' && ch <= '9' {
							nlen = nlen*10 + int(ch-'0')
						}
					}
					if nlen <= len(member) {
						name = strings.TrimRight(string(member[:nlen]), "\x00")
						member = member[nlen:]
					}
				}
				pos = dataEnd + (msz & 1)
				if strings.HasPrefix(name, "__.SYMDEF") || name == "/" || name == "//" {
					continue
				}
				objMembers++
				if len(member) < 4 {
					t.Fatalf("archive member %q too small (%d B)", name, len(member))
				}
				magic := binary.LittleEndian.Uint32(member[:4])
				if magic == 0x0b17c0de || bytes.HasPrefix(member, []byte{'B', 'C', 0xc0, 0xde}) {
					t.Fatalf("archive member %q is LLVM bitcode (magic=%#08x), want native Mach-O", name, magic)
				}
				mf, merr := macho.NewFile(bytes.NewReader(member))
				if merr != nil {
					t.Fatalf("archive member %q is not valid Mach-O (magic=%#08x): %v", name, magic, merr)
				}
				if sec := mf.Section("__text"); sec != nil && mf.Symtab != nil {
					if secData, derr := sec.Data(); derr == nil {
						for _, sym := range mf.Symtab.Syms {
							if sym.Name == "_c_leaf_load" {
								off := sym.Value - sec.Addr
								w := binary.LittleEndian.Uint32(secData[off : off+4])
								if !isFrameStore(w) {
									t.Fatalf("archive native _c_leaf_load first insn %#08x is not stp x29, x30", w)
								}
								sawCLeaf = true
							}
						}
					}
				}
				_ = mf.Close()
			}
			if objMembers < 2 || !sawCLeaf {
				t.Fatalf("archive check incomplete: objMembers=%d sawCLeaf=%v", objMembers, sawCLeaf)
			}
		})
	})

	// Negative control: native C compilation without DisableShrinkWrap shrink-wraps.
	cSrcDir := t.TempDir()
	cSrcPath := filepath.Join(cSrcDir, "leaf.c")
	if err := os.WriteFile(cSrcPath, []byte(cCode), 0o600); err != nil {
		t.Fatal(err)
	}
	var cOffBuf bytes.Buffer
	if err := compileNativeUnitToObject(context.Background(), realBe.ClangPath(), darwinSpec, nil, cSrcPath, nativeDisableShrinkWrapFlags(cSrcPath, false, false), false, t.TempDir(), &cOffBuf); err != nil {
		t.Fatalf("compileNativeUnitToObject(disable=false): %v", err)
	}
	mfOff, err := macho.NewFile(bytes.NewReader(cOffBuf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer mfOff.Close()
	secOff := mfOff.Section("__text")
	dataOff, err := secOff.Data()
	if err != nil {
		t.Fatal(err)
	}
	for _, sym := range mfOff.Symtab.Syms {
		if sym.Name == "_c_leaf_load" {
			off := sym.Value - secOff.Addr
			if wOff := binary.LittleEndian.Uint32(dataOff[off : off+4]); isFrameStore(wOff) {
				t.Fatalf("native C negative control expected shrink-wrap past entry, got stp %#08x", wOff)
			}
		}
	}
}

type shrinkWrapRecBackend struct {
	inner        *llvm.Backend
	disableTrue  atomic.Int64
	disableFalse atomic.Int64
	emitBitcode  atomic.Int64
}

func (r *shrinkWrapRecBackend) ID() string            { return r.inner.ID() }
func (r *shrinkWrapRecBackend) Fingerprint() [32]byte { return r.inner.Fingerprint() }
func (r *shrinkWrapRecBackend) ClangPath() string     { return r.inner.ClangPath() }
func (r *shrinkWrapRecBackend) Close() error          { return nil }
func (r *shrinkWrapRecBackend) CompileCGU(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	if opts.DisableShrinkWrap {
		r.disableTrue.Add(1)
	} else {
		r.disableFalse.Add(1)
	}
	if opts.EmitBitcode {
		r.emitBitcode.Add(1)
	}
	return r.inner.CompileCGU(cgu, opts)
}
func (r *shrinkWrapRecBackend) CompileIR(irText string, opts backend.Options) (*backend.CompileOutput, error) {
	if opts.DisableShrinkWrap {
		r.disableTrue.Add(1)
	} else {
		r.disableFalse.Add(1)
	}
	if opts.EmitBitcode {
		r.emitBitcode.Add(1)
	}
	return r.inner.CompileIR(irText, opts)
}
