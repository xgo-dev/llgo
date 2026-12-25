package dag

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestBuildEntryMainCGU_AllTargets(t *testing.T) {
	targets := []struct {
		goos, goarch string
		wantSig      string
	}{
		{"darwin", "arm64", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"linux", "amd64", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"linux", "386", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"windows", "amd64", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"wasip1", "wasm", "define i32 @main(i32 %p0, ptr %p1)"},
	}

	inits := []string{"example.com/a.init", "example.com/b.init"}
	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			cgu, err := buildEntryMainCGU(spec, inits, "main.main")
			if err != nil {
				t.Fatalf("buildEntryMainCGU: %v", err)
			}
			if cgu.Hash == ([32]byte{}) {
				t.Fatal("expected non-zero CGU hash")
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			if !strings.Contains(ir, tc.wantSig) {
				t.Fatalf("IR missing %q:\n%s", tc.wantSig, ir)
			}
			for _, sym := range []string{`@"example.com/a.init"()`, `@"example.com/b.init"()`, `@"main.main"()`} {
				if !strings.Contains(ir, sym) {
					t.Fatalf("IR missing call to %s:\n%s", sym, ir)
				}
			}
			for _, forbid := range []string{"fflush", "stdout", "stdio", "printf"} {
				if strings.Contains(ir, forbid) {
					t.Fatalf("entry main CGU must not reference libc/stdio symbol %q:\n%s", forbid, ir)
				}
			}
		})
	}
}

func TestBuildEntryMainCGU_EmbeddedTarget(t *testing.T) {
	inits := []string{"runtime.init", "example.com/app.init"}
	cases := []struct {
		preset       string
		wantAddrSize int64
	}{
		{"cortex-m0", 4},
		{"cortex-m4", 4},
		{"riscv32-none", 4},
		{"aarch64-none-elf", 8},
	}
	for _, tc := range cases {
		t.Run(tc.preset, func(t *testing.T) {
			spec, err := target.Resolve("", "", tc.preset)
			if err != nil {
				t.Fatalf("target.Resolve(%q): %v", tc.preset, err)
			}
			cgu, err := buildEntryMainCGUWithArgs(spec, inits, "main.main", "runtime.initArgsEnv")
			if err != nil {
				t.Fatalf("buildEntryMainCGUWithArgs: %v", err)
			}
			if cgu.AddrSize != tc.wantAddrSize {
				t.Fatalf("cgu.AddrSize = %d, want %d", cgu.AddrSize, tc.wantAddrSize)
			}
			mainFn := cgu.Func("main")
			if mainFn == nil {
				t.Fatal("missing synthesized C main function")
			}
			if len(mainFn.Spec.Sig.Params) != 0 {
				t.Fatalf("embedded entry main must take 0 params, got %d", len(mainFn.Spec.Sig.Params))
			}
			if !mainFn.Spec.HasAttr(lir.AttrNoUnwind) {
				t.Fatal("embedded entry main must carry AttrNoUnwind")
			}
			if cgu.Func("runtime.initArgsEnv") != nil {
				t.Fatal("embedded entry main must not declare or invoke runtime.initArgsEnv")
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			if !strings.Contains(ir, "define i32 @main()") {
				t.Fatalf("expected 0-arg C main definition:\n%s", ir)
			}
			if !strings.Contains(ir, "nounwind") {
				t.Fatalf("expected nounwind attribute on embedded entry main:\n%s", ir)
			}
			if strings.Contains(ir, "initArgsEnv") {
				t.Fatalf("embedded entry main must not reference initArgsEnv:\n%s", ir)
			}
			for _, sym := range []string{`@"runtime.init"()`, `@"example.com/app.init"()`, `@"main.main"()`} {
				if !strings.Contains(ir, sym) {
					t.Fatalf("IR missing call to %s:\n%s", sym, ir)
				}
			}
		})
	}
}

func TestComputeCodegenConfigDigest_TargetABIAndBareMetal(t *testing.T) {
	baseSpec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	cfg := build.Config{OptLevel: build.OptOs}
	d1 := computeCodegenConfigDigest(baseSpec, cfg, "nogc", coro.ModeNone)

	abiSpec := *baseSpec
	abiSpec.TargetABI = "ilp32d"
	d2 := computeCodegenConfigDigest(&abiSpec, cfg, "nogc", coro.ModeNone)
	if d1 == d2 {
		t.Fatal("computeCodegenConfigDigest must distinguish different TargetABI values (ilp32 vs ilp32d)")
	}

	hostSpec := &target.Spec{
		GOOS:     "linux",
		GOARCH:   "riscv64",
		Triple:   "riscv64-unknown-linux-gnu",
		CPU:      "generic-rv64",
		Features: "+m,+a,+c",
	}
	hostSpec.Finalize()
	bmSpec := *hostSpec
	bmSpec.BuildTags = []string{"baremetal"}
	bmSpec.Finalize()
	if computeCodegenConfigDigest(hostSpec, cfg, "nogc", coro.ModeNone) ==
		computeCodegenConfigDigest(&bmSpec, cfg, "nogc", coro.ModeNone) {
		t.Fatal("computeCodegenConfigDigest must distinguish IsBareMetal() specs (-ffunction-sections/-fdata-sections)")
	}
}
