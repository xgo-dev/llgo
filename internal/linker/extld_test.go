package linker

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestPlanExtLDAndExtLDFlags(t *testing.T) {
	t.Run("darwin_compiler_driver_and_extldflags", func(t *testing.T) {
		spec, err := target.Resolve("darwin", "arm64", "")
		if err != nil {
			t.Fatal(err)
		}
		baseCfg := Config{
			Target:     spec,
			Tools:      &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "/usr/bin/ld", SDKPath: "/SDK"},
			Output:     "/tmp/app",
			Inputs:     []Input{{Path: "/tmp/a.o", Kind: InputObject}},
			ExtraFlags: []string{"-Wl,-u,_keep"},
			ExtLDFlags: []string{"-Wl,-rpath,/opt/custom"},
		}
		directPlan, err := PlanLink(baseCfg)
		if err != nil {
			t.Fatalf("PlanLink(direct): %v", err)
		}
		if directPlan.Tool != "/usr/bin/ld" {
			t.Fatalf("direct Tool = %q, want /usr/bin/ld", directPlan.Tool)
		}
		if !slices.Contains(directPlan.DirectArgs, "-rpath") || !slices.Contains(directPlan.DirectArgs, "/opt/custom") {
			t.Fatalf("direct darwin plan missing unwrapped ExtLDFlags: %q", directPlan.DirectArgs)
		}

		// Explicit -extld compiler driver switches Darwin from direct ld to the specified driver.
		extCfg := baseCfg
		extCfg.ExtLD = "/opt/cc/my-clang"
		extPlan, err := PlanLink(extCfg)
		if err != nil {
			t.Fatalf("PlanLink(extld): %v", err)
		}
		if extPlan.Tool != "/opt/cc/my-clang" {
			t.Fatalf("extld Tool = %q, want /opt/cc/my-clang", extPlan.Tool)
		}
		if !slices.Contains(extPlan.DirectArgs, "-Wl,-rpath,/opt/custom") {
			t.Fatalf("extld darwin plan missing ExtLDFlags: %q", extPlan.DirectArgs)
		}
		if ConfigDigest(directPlan) == ConfigDigest(extPlan) {
			t.Fatal("ConfigDigest must change when ExtLD changes")
		}
	})

	t.Run("linux_extld_gcc_and_mold", func(t *testing.T) {
		spec, err := target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatal(err)
		}
		cfg := Config{
			Target:     spec,
			Tools:      &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "ld.lld"},
			Output:     "/tmp/app",
			Inputs:     []Input{{Path: "/tmp/a.o", Kind: InputObject}},
			ExtLD:      "/usr/bin/gcc",
			ExtLDFlags: []string{"-Wl,--as-needed", "-Wl,-z,relro"},
		}
		plan, err := PlanLink(cfg)
		if err != nil {
			t.Fatalf("PlanLink(gcc): %v", err)
		}
		if plan.Tool != "/usr/bin/gcc" {
			t.Fatalf("Tool = %q, want /usr/bin/gcc", plan.Tool)
		}
		if slices.ContainsFunc(plan.DirectArgs, func(a string) bool { return len(a) >= 9 && a[:9] == "--target=" }) {
			t.Fatalf("non-clang ExtLD gcc must not receive clang --target= flag: %q", plan.DirectArgs)
		}
		if !slices.Contains(plan.DirectArgs, "-Wl,-z,relro") {
			t.Fatalf("missing ExtLDFlags in linux plan: %q", plan.DirectArgs)
		}

		// Direct linker override selects -fuse-ld=mold when driving clang.
		moldCfg := cfg
		moldCfg.ExtLD = "mold"
		moldPlan, err := PlanLink(moldCfg)
		if err != nil {
			t.Fatalf("PlanLink(mold): %v", err)
		}
		if moldPlan.Tool != "/usr/bin/clang" || !slices.Contains(moldPlan.DirectArgs, "-fuse-ld=mold") {
			t.Fatalf("unexpected mold plan: tool=%q args=%q", moldPlan.Tool, moldPlan.DirectArgs)
		}
	})

	t.Run("wasm_and_windows_extld", func(t *testing.T) {
		wasmSpec, err := target.Resolve("wasip1", "wasm", "")
		if err != nil {
			t.Fatal(err)
		}
		wPlan, err := PlanLink(Config{
			Target:     wasmSpec,
			Output:     "/tmp/app.wasm",
			Inputs:     []Input{{Path: "/tmp/a.o", Kind: InputObject}},
			ExtLD:      "/opt/llvm/bin/wasm-ld",
			ExtLDFlags: []string{"--allow-undefined"},
		})
		if err != nil {
			t.Fatalf("PlanLink(wasm): %v", err)
		}
		if wPlan.Tool != "/opt/llvm/bin/wasm-ld" || !slices.Contains(wPlan.DirectArgs, "--allow-undefined") {
			t.Fatalf("unexpected wasm plan: tool=%q args=%q", wPlan.Tool, wPlan.DirectArgs)
		}

		winSpec, err := target.Resolve("windows", "amd64", "")
		if err != nil {
			t.Fatal(err)
		}
		winPlan, err := PlanLink(Config{
			Target:     winSpec,
			Output:     "/tmp/app.exe",
			Inputs:     []Input{{Path: "/tmp/a.obj", Kind: InputObject}},
			ExtLD:      "/opt/llvm/bin/lld-link",
			ExtLDFlags: []string{"/SUBSYSTEM:CONSOLE"},
		})
		if err != nil {
			t.Fatalf("PlanLink(windows): %v", err)
		}
		if winPlan.Tool != "/opt/llvm/bin/lld-link" || !slices.Contains(winPlan.DirectArgs, "/SUBSYSTEM:CONSOLE") {
			t.Fatalf("unexpected windows plan: tool=%q args=%q", winPlan.Tool, winPlan.DirectArgs)
		}
	})
}
