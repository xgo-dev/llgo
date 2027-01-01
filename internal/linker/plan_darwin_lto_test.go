package linker

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestPlanLinkDarwinLibLTO(t *testing.T) {
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"}
	libLTO := "/opt/homebrew/opt/llvm@23/lib/libLTO.dylib"

	t.Run("direct_ld64_injects_lto_library", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:  spec,
			Tools:   &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/usr/bin/ld", LibLTO: libLTO},
			Output:  "app",
			Inputs:  []Input{{Path: "a.o", Kind: InputBitcode}},
			LTOMode: LTOFull,
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		assertContainsSeq(t, plan.Args, "-lto_library", libLTO)
	})

	t.Run("clang_driver_injects_wl_lto_library", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:  spec,
			Tools:   &toolchain.NativeToolchain{Clang: "/opt/homebrew/opt/llvm@23/bin/clang", LibLTO: libLTO},
			Output:  "app",
			Inputs:  []Input{{Path: "a.o", Kind: InputBitcode}},
			LTOMode: LTOThin,
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		if !slices.Contains(plan.Args, "-Wl,-lto_library,"+libLTO) {
			t.Fatalf("missing -Wl,-lto_library in %v", plan.Args)
		}
	})

	t.Run("explicit_override_not_duplicated", func(t *testing.T) {
		custom := "/custom/libLTO.dylib"
		plan, err := PlanLink(Config{
			Target:     spec,
			Tools:      &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/usr/bin/ld", LibLTO: libLTO},
			Output:     "app",
			Inputs:     []Input{{Path: "a.o", Kind: InputBitcode}},
			LTOMode:    LTOFull,
			ExtLDFlags: []string{"-Wl,-lto_library," + custom},
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		if countOccurrences(plan.Args, "-lto_library") != 1 || slices.Contains(plan.Args, libLTO) {
			t.Fatalf("unexpected duplicate -lto_library in %v", plan.Args)
		}
	})

	t.Run("ld64_lld_skips_lto_library", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:  spec,
			Tools:   &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/opt/homebrew/bin/ld64.lld", LibLTO: libLTO},
			Output:  "app",
			Inputs:  []Input{{Path: "a.o", Kind: InputBitcode}},
			LTOMode: LTOFull,
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		if slices.Contains(plan.Args, "-lto_library") {
			t.Fatalf("ld64.lld must not receive -lto_library: %v", plan.Args)
		}
	})

	t.Run("lto_off_skips_lto_library", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:  spec,
			Tools:   &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/usr/bin/ld", LibLTO: libLTO},
			Output:  "app",
			Inputs:  []Input{{Path: "a.o"}},
			LTOMode: LTOOff,
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		if slices.Contains(plan.Args, "-lto_library") {
			t.Fatalf("LTOOff must not receive -lto_library: %v", plan.Args)
		}
	})

	t.Run("object_path_lto_emitted_when_debug_preserved", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:  spec,
			Tools:   &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/usr/bin/ld", LibLTO: libLTO},
			Output:  "/tmp/app",
			Inputs:  []Input{{Path: "a.o", Kind: InputBitcode}},
			LTOMode: LTOThin,
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		assertContainsSeq(t, plan.Args, "-object_path_lto", "/tmp/app.lto.o")

		stripped, err := PlanLink(Config{
			Target:     spec,
			Tools:      &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/usr/bin/ld", LibLTO: libLTO},
			Output:     "/tmp/app",
			Inputs:     []Input{{Path: "a.o", Kind: InputBitcode}},
			LTOMode:    LTOThin,
			StripDebug: true,
		})
		if err != nil {
			t.Fatalf("PlanLink stripped: %v", err)
		}
		if slices.Contains(stripped.Args, "-object_path_lto") {
			t.Fatalf("StripDebug must not emit -object_path_lto: %v", stripped.Args)
		}
	})
}

func TestResolveExternalInputsIgnoresDarwinLTOLibrary(t *testing.T) {
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"}
	tmp := t.TempDir()
	libLTO := filepath.Join(tmp, "libLTO.dylib")
	if err := os.WriteFile(libLTO, []byte("fake-lto"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Plant a decoy matching "-l to_library" in LibDirs so we verify
	// "-lto_library" is never misparsed as a "-l" library search flag.
	decoy := filepath.Join(tmp, "libto_library.dylib")
	if err := os.WriteFile(decoy, []byte("decoy"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		tools *toolchain.NativeToolchain
	}{
		{
			name:  "direct_ld64",
			tools: &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/usr/bin/ld", LibLTO: libLTO},
		},
		{
			name:  "clang_driver",
			tools: &toolchain.NativeToolchain{Clang: "/opt/homebrew/opt/llvm@23/bin/clang", LibLTO: libLTO},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := PlanLink(Config{
				Target:  spec,
				Tools:   tc.tools,
				Output:  filepath.Join(tmp, "app"),
				Inputs:  []Input{{Path: "a.o", Kind: InputBitcode}},
				LibDirs: []string{tmp},
				LTOMode: LTOFull,
			})
			if err != nil {
				t.Fatalf("PlanLink: %v", err)
			}
			if got := plan.ResolveExternalInputs(); len(got) != 0 {
				t.Fatalf("ResolveExternalInputs() = %+v, want empty", got)
			}
		})
	}
}
