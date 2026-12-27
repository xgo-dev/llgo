package dag

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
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
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("external PCLN runtime load test requires darwin or linux")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("external PCLN runtime load test requires amd64 or arm64")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not found")
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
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

	// 2. background: resolves with sidecar present and soft-fails when removed.
	bgBin := buildBin("app_bg", build.PCLNLoadBackground, 0)
	out, err = exec.Command(bgBin).CombinedOutput()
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

	// 3. none: sidecar exists on disk, but runtime never loads it.
	noneBin := buildBin("app_none", build.PCLNLoadNone, 0)
	out, err = exec.Command(noneBin).CombinedOutput()
	if err != nil {
		t.Fatalf("none with sidecar failed: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "true:false:0" {
		t.Fatalf("none output = %q, want %q", got, "true:false:0")
	}
}
