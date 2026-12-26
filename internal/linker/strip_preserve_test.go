package linker

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestPlanLinkPreserveDebugWithStripAndDarwinMapFile(t *testing.T) {
	// Darwin direct ld: Strip + PreserveDebug emits -x WITHOUT -S, and -map canonicalizes.
	d1, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		Tools:         &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
		Output:        "/tmp/a",
		Inputs:        []Input{{Path: "main.o"}},
		Strip:         true,
		PreserveDebug: true,
		MapFile:       "/tmp/run1/out.map",
	})
	if err != nil {
		t.Fatalf("PlanLink darwin preserve debug: %v", err)
	}
	if !slices.Contains(d1.Args, "-x") || slices.Contains(d1.Args, "-S") {
		t.Fatalf("darwin Strip+PreserveDebug args = %v, want -x without -S", d1.Args)
	}
	assertContainsSeq(t, d1.Args, "-map", "/tmp/run1/out.map")

	d2, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		Tools:         &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
		Output:        "/tmp/b",
		Inputs:        []Input{{Path: "main.o"}},
		Strip:         true,
		PreserveDebug: true,
		MapFile:       "/tmp/run2/other.map",
	})
	if err != nil {
		t.Fatalf("PlanLink darwin map2: %v", err)
	}
	if ConfigDigest(d1) != ConfigDigest(d2) {
		t.Fatal("ConfigDigest must ignore transient MapFile paths")
	}

	// Linux clang driver: Strip + PreserveDebug emits -Wl,-x WITHOUT -Wl,-s or -Wl,-S.
	lin, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		Tools:         &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "ld.lld"},
		Output:        "/tmp/app",
		Inputs:        []Input{{Path: "main.o"}},
		Strip:         true,
		PreserveDebug: true,
	})
	if err != nil {
		t.Fatalf("PlanLink linux preserve debug: %v", err)
	}
	if !slices.Contains(lin.Args, "-Wl,-x") || slices.Contains(lin.Args, "-Wl,-s") || slices.Contains(lin.Args, "-Wl,-S") {
		t.Fatalf("linux Strip+PreserveDebug args = %v, want -Wl,-x without -Wl,-s/-Wl,-S", lin.Args)
	}

	// Windows lld-link: Strip + PreserveDebug omits /DEBUG:NONE.
	win, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "windows", GOARCH: "amd64"},
		Output:        "app.exe",
		Inputs:        []Input{{Path: "main.obj"}},
		Strip:         true,
		PreserveDebug: true,
	})
	if err != nil {
		t.Fatalf("PlanLink windows preserve debug: %v", err)
	}
	if slices.Contains(win.Args, "/DEBUG:NONE") {
		t.Fatalf("windows Strip+PreserveDebug unexpectedly emitted /DEBUG:NONE: %v", win.Args)
	}

	// Wasm: Strip + PreserveDebug omits --strip-all and --strip-debug.
	wasm, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
		Output:        "app.wasm",
		Inputs:        []Input{{Path: "main.o"}},
		Strip:         true,
		PreserveDebug: true,
	})
	if err != nil {
		t.Fatalf("PlanLink wasm preserve debug: %v", err)
	}
	if slices.Contains(wasm.Args, "--strip-all") || slices.Contains(wasm.Args, "--strip-debug") {
		t.Fatalf("wasm Strip+PreserveDebug unexpectedly emitted strip flag: %v", wasm.Args)
	}
}
