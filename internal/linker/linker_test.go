package linker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestEnumStringsAndValidation(t *testing.T) {
	if got := []string{BuildModeExe.String(), BuildModeCArchive.String(), BuildModeCShared.String(), BuildModePlugin.String(), BuildMode(99).String()}; !slices.Equal(got, []string{"exe", "c-archive", "c-shared", "plugin", "BuildMode(99)"}) {
		t.Fatalf("BuildMode.String() = %v", got)
	}
	if got := []string{LTOOff.String(), LTOThin.String(), LTOFull.String(), LTOMode(9).String()}; !slices.Equal(got, []string{"off", "thin", "full", "LTOMode(9)"}) {
		t.Fatalf("LTOMode.String() = %v", got)
	}
	if got := []string{InputObject.String(), InputBitcode.String(), InputArchive.String(), InputSharedLib.String(), InputKind(7).String()}; !slices.Equal(got, []string{"object", "bitcode", "archive", "shared", "InputKind(7)"}) {
		t.Fatalf("InputKind.String() = %v", got)
	}

	validTarget := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	validIn := []Input{{Path: "main.o", Kind: InputObject}}
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"nil_target", Config{Output: "a.out", Inputs: validIn}},
		{"empty_target", Config{Target: &target.Spec{}, Output: "a.out", Inputs: validIn}},
		{"unresolvable_target", Config{Target: &target.Spec{GOOS: "linux"}, Output: "a.out", Inputs: validIn}},
		{"unknown_os_arch", Config{Target: &target.Spec{GOOS: "plan9", GOARCH: "mips"}, Output: "a.out", Inputs: validIn}},
		{"empty_output", Config{Target: validTarget, Inputs: validIn}},
		{"no_inputs", Config{Target: validTarget, Output: "a.out"}},
		{"empty_input_path", Config{Target: validTarget, Output: "a.out", Inputs: []Input{{Path: "  "}}}},
		{"bad_build_mode", Config{Target: validTarget, Output: "a.out", Inputs: validIn, BuildMode: BuildMode(99)}},
		{"bad_lto_mode", Config{Target: validTarget, Output: "a.out", Inputs: validIn, LTOMode: LTOMode(99)}},
		{"bad_input_kind", Config{Target: validTarget, Output: "a.out", Inputs: []Input{{Path: "a.o", Kind: InputKind(99)}}}},
		{"shared_in_archive", Config{Target: validTarget, Output: "liba.a", BuildMode: BuildModeCArchive, Inputs: []Input{{Path: "libx.so", Kind: InputSharedLib}}}},
		{"race_on_wasm", Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, Output: "a.wasm", Inputs: validIn, Race: true}},
		{"asan_on_windows", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: validIn, ASan: true}},
		{"pgo_on_embedded", Config{Target: &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf"}, Output: "fw.elf", Inputs: validIn, PGOProfile: "a.profdata"}},
		{"race_on_c_archive", Config{Target: validTarget, Output: "liba.a", BuildMode: BuildModeCArchive, Inputs: validIn, Race: true}},
		{"pgo_on_c_archive", Config{Target: validTarget, Output: "liba.a", BuildMode: BuildModeCArchive, Inputs: validIn, PGOProfile: "generate"}},
	} {
		if _, err := PlanLink(tc.cfg); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestSymbolicLinkerNormalization(t *testing.T) {
	in := []Input{{Path: "main.o"}}
	cases := []struct {
		name     string
		cfg      Config
		wantTool string
	}{
		{
			"darwin_ld64",
			Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, Tools: &toolchain.NativeToolchain{Linker: "ld64", SDKPath: "/sdk"}, Output: "app", Inputs: in},
			"/usr/bin/ld",
		},
		{
			"darwin_lld",
			Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, Tools: &toolchain.NativeToolchain{Linker: "lld", SDKPath: "/sdk"}, Output: "app", Inputs: in},
			"ld64.lld",
		},
		{
			"linux_lld_direct",
			Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Tools: &toolchain.NativeToolchain{Linker: "lld"}, Output: "app", Inputs: in},
			"ld.lld",
		},
		{
			"linux_path_lld_direct",
			Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Tools: &toolchain.NativeToolchain{Linker: "/opt/llvm/bin/lld"}, Output: "app", Inputs: in},
			"/opt/llvm/bin/ld.lld",
		},
		{
			"windows_lld",
			Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Tools: &toolchain.NativeToolchain{Linker: "lld"}, Output: "app.exe", Inputs: in},
			"lld-link",
		},
		{
			"wasm_lld",
			Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, Tools: &toolchain.NativeToolchain{Linker: "lld"}, Output: "app.wasm", Inputs: in},
			"wasm-ld",
		},
		{
			"embedded_lld",
			Config{Target: &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf"}, Tools: &toolchain.NativeToolchain{Linker: "lld"}, Output: "fw.elf", Inputs: in},
			"ld.lld",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := PlanLink(tc.cfg)
			if err != nil {
				t.Fatalf("PlanLink: %v", err)
			}
			if p.Tool != tc.wantTool {
				t.Fatalf("Tool = %q, want %q", p.Tool, tc.wantTool)
			}
			if filepath.Base(p.Tool) == "lld" {
				t.Fatalf("must never plan bare lld binary: %q", p.Tool)
			}
		})
	}
}

func TestPlanLinkDarwinAndIOS(t *testing.T) {
	// Direct /usr/bin/ld fast path with framework dedup + -install_name.
	plan, err := PlanLink(Config{
		Target:      &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.2"},
		Tools:       &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
		Output:      "/out/libapp.dylib",
		BuildMode:   BuildModeCShared,
		LTOMode:     LTOThin,
		LTOCacheDir: "/cache/lto",
		Inputs:      []Input{{Path: "a.o"}, {Path: "b.o"}},
		Frameworks:  []string{"CoreFoundation", "Security", "CoreFoundation", "", "Foundation"},
		LibDirs:     []string{"/opt/lib", "/opt/lib"},
		Libs:        []string{"z"},
		RPaths:      []string{"@loader_path", "@loader_path"},
		KeepSymbols: []string{"_entry", "_entry"},
		Strip:       true,
	})
	if err != nil {
		t.Fatalf("PlanLink darwin direct: %v", err)
	}
	if plan.Tool != "/usr/bin/ld" {
		t.Fatalf("Tool = %q, want /usr/bin/ld", plan.Tool)
	}
	assertContainsSeq(t, plan.Args, "-o", "/out/libapp.dylib")
	assertContainsSeq(t, plan.Args, "-arch", "arm64")
	assertContainsSeq(t, plan.Args, "-platform_version", "macos", "14.2.0", "14.2.0")
	assertContainsSeq(t, plan.Args, "-syslibroot", "/SDKs/MacOSX.sdk")
	assertContainsSeq(t, plan.Args, "-dylib", "-install_name", "@rpath/libapp.dylib")
	assertContainsAll(t, plan.Args, "-dead_strip", "-S", "-x", "-lSystem", "-lz", "-L/opt/lib")
	assertContainsSeq(t, plan.Args, "-cache_path_lto", "/cache/lto")
	assertContainsSeq(t, plan.Args, "-u", "_entry")
	assertContainsSeq(t, plan.Args, "-rpath", "@loader_path")
	assertContainsSeq(t, plan.Args, "-framework", "CoreFoundation", "-framework", "Security", "-framework", "Foundation")
	if countOccurrences(plan.Args, "CoreFoundation") != 1 {
		t.Fatalf("duplicate CoreFoundation framework in %v", plan.Args)
	}

	// iOS device and iOS simulator platform_version detection.
	iosDev, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "ios", GOARCH: "arm64"},
		Tools:  &toolchain.NativeToolchain{SDKPath: "/SDKs/iPhoneOS.sdk"},
		Output: "app", Inputs: []Input{{Path: "main.o"}},
	})
	if err != nil {
		t.Fatalf("PlanLink ios device: %v", err)
	}
	assertContainsSeq(t, iosDev.Args, "-platform_version", "ios", "15.0.0", "15.0.0")

	iosSim, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "ios", GOARCH: "arm64", Triple: "arm64-apple-ios17.2-simulator"},
		Tools:  &toolchain.NativeToolchain{SDKPath: "/SDKs/iPhoneSimulator.sdk"},
		Output: "app", Inputs: []Input{{Path: "main.o"}},
	})
	if err != nil {
		t.Fatalf("PlanLink ios simulator: %v", err)
	}
	assertContainsSeq(t, iosSim.Args, "-platform_version", "ios-simulator", "17.2.0", "17.2.0")

	// Clang fallback on race, asan (with -Wl,-install_name), PGO, or missing SDKPath.
	for _, tc := range []struct {
		name string
		cfg  Config
		want []string
	}{
		{
			"race_thinlto",
			Config{
				Target: &target.Spec{GOOS: "darwin", GOARCH: "amd64"},
				Tools:  &toolchain.NativeToolchain{Clang: "/usr/bin/clang", SDKPath: "/SDKs/MacOSX.sdk"},
				Output: "app", Inputs: []Input{{Path: "a.o"}}, Race: true, LTOMode: LTOThin, LTOCacheDir: "/tmp/lto",
			},
			[]string{"-arch", "x86_64", "-Wl,-dead_strip", "-fsanitize=thread", "-flto=thin", "-Wl,-cache_path_lto,/tmp/lto"},
		},
		{
			"asan_plugin",
			Config{
				Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
				Tools:  &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
				Output: "/dir/p.dylib", BuildMode: BuildModePlugin, Inputs: []Input{{Path: "a.o"}}, ASan: true,
			},
			[]string{"-dynamiclib", "-Wl,-install_name,@rpath/p.dylib", "-fsanitize=address", "-Wl,-dead_strip"},
		},
		{
			"pgo",
			Config{
				Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
				Tools:  &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
				Output: "app", Inputs: []Input{{Path: "a.o"}}, PGOProfile: "/p/app.profdata",
			},
			[]string{"-fprofile-instr-use=/p/app.profdata"},
		},
		{
			"missing_sdk",
			Config{
				Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
				Output: "app", Inputs: []Input{{Path: "a.o"}}, StripDebug: true,
			},
			[]string{"-Wl,-dead_strip", "-Wl,-S"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := PlanLink(tc.cfg)
			if err != nil {
				t.Fatalf("PlanLink failed: %v", err)
			}
			if !strings.HasSuffix(p.Tool, "clang") {
				t.Fatalf("Tool = %q, want clang fallback", p.Tool)
			}
			assertContainsAll(t, p.Args, tc.want...)
		})
	}
}

func TestPlanLinkLinuxCrossAndLDFlags(t *testing.T) {
	// Empty Triple on linux/arm64 derives --target=aarch64-unknown-linux-gnu and wraps Target.LDFlags cleanly.
	clangPlan, err := PlanLink(Config{
		Target: &target.Spec{
			GOOS: "linux", GOARCH: "arm64",
			LDFlags: []string{"--gc-sections", "--build-id=none", "-z", "notext", "-static"},
		},
		Tools:         &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "ld.lld"},
		Output:        "/out/libfoo.so",
		BuildMode:     BuildModeCShared,
		LTOMode:       LTOThin,
		LTOCacheDir:   "/tmp/thinlto",
		Inputs:        []Input{{Path: "a.o"}, {Path: "b.a", Kind: InputArchive}},
		RPaths:        []string{"$ORIGIN", "$ORIGIN/../lib"},
		ExportDynamic: true,
		Strip:         true,
		KeepSymbols:   []string{"main.Entry"},
	})
	if err != nil {
		t.Fatalf("PlanLink linux clang: %v", err)
	}
	if clangPlan.Tool != "/usr/bin/clang" {
		t.Fatalf("Tool = %q, want /usr/bin/clang", clangPlan.Tool)
	}
	assertContainsAll(t, clangPlan.Args,
		"--target=aarch64-unknown-linux-gnu", "-fuse-ld=lld", "-shared", "-Wl,-soname,libfoo.so",
		"-Wl,--gc-sections", "-Wl,--icf=safe", "-Wl,-z,pack-relative-relocs",
		"-flto=thin", "-Wl,--thinlto-cache-dir=/tmp/thinlto",
		"-Wl,--export-dynamic", "-Wl,-s", "-Wl,-u,main.Entry",
		"-Wl,-rpath,$ORIGIN", "-Wl,-rpath,$ORIGIN/../lib",
		"-Wl,--build-id=none", "-Wl,-z,notext", "-static",
	)
	if countOccurrences(clangPlan.Args, "-Wl,--gc-sections") != 1 || slices.Contains(clangPlan.Args, "--gc-sections") {
		t.Fatalf("unexpected --gc-sections handling: %v", clangPlan.Args)
	}

	// Direct ld.lld with empty Triple emits -m aarch64linux and -soname.
	direct, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "linux", GOARCH: "arm64"},
		Tools:         &toolchain.NativeToolchain{Linker: "ld.lld"},
		Output:        "/tmp/libplug.so",
		BuildMode:     BuildModePlugin,
		Inputs:        []Input{{Path: "main.o"}},
		ExportDynamic: true,
		StripDebug:    true,
		RPaths:        []string{"/opt/lib"},
	})
	if err != nil {
		t.Fatalf("PlanLink direct lld: %v", err)
	}
	if direct.Tool != "ld.lld" {
		t.Fatalf("Tool = %q, want ld.lld", direct.Tool)
	}
	assertContainsSeq(t, direct.Args, "-m", "aarch64linux")
	assertContainsSeq(t, direct.Args, "-soname", "libplug.so")
	assertContainsAll(t, direct.Args, "-shared", "--gc-sections", "--icf=safe", "--export-dynamic", "-S")
	assertContainsSeq(t, direct.Args, "-z", "pack-relative-relocs")
	assertContainsSeq(t, direct.Args, "-rpath", "/opt/lib")

	// Non-lld linker omits lld-only flags.
	bfd, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		Tools:  &toolchain.NativeToolchain{Clang: "clang", Linker: "bfd"},
		Output: "app", Inputs: []Input{{Path: "main.o"}},
	})
	if err != nil {
		t.Fatalf("PlanLink bfd: %v", err)
	}
	assertContainsAll(t, bfd.Args, "--target=x86_64-unknown-linux-gnu", "-fuse-ld=bfd", "-Wl,--gc-sections")
	if slices.Contains(bfd.Args, "-Wl,-z,pack-relative-relocs") || slices.Contains(bfd.Args, "-Wl,--icf=safe") {
		t.Fatalf("unexpected lld-only flags for bfd linker: %v", bfd.Args)
	}
}

func TestPlanLinkWindowsWasmEmbeddedArchive(t *testing.T) {
	// Windows direct below threshold.
	winDirect, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "app.dll", BuildMode: BuildModeCShared,
		Strip: true, LibDirs: []string{`C:\sdk\lib`}, Libs: []string{"kernel32", "ws2_32.lib"},
		Inputs: []Input{{Path: "main.obj"}}, KeepSymbols: []string{"DllMain"},
	})
	if err != nil || winDirect.Tool != "lld-link" || winDirect.ResponseFile != "" || winDirect.ResponseBody != "" {
		t.Fatalf("unexpected windows direct plan: tool=%q rsp=%q err=%v", winDirect.Tool, winDirect.ResponseFile, err)
	}
	assertContainsAll(t, winDirect.Args, "/OUT:app.dll", "/MACHINE:X64", "/DLL", "/OPT:REF", "/OPT:ICF", "/DEBUG:NONE", "/INCLUDE:DllMain", `/LIBPATH:C:\sdk\lib`, "kernel32.lib", "ws2_32.lib")

	// Windows @rsp: ResponseBody populated, ResponseFile left empty (private per-Link staging), exact quoting round-trip.
	winRsp, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "windows", GOARCH: "arm64"}, WorkDir: "/tmp/winwork",
		Output: `C:\Out Dir\hello.exe`,
		Inputs: []Input{
			{Path: `C:\Program Files\My App\main.obj`},
			{Path: `C:\Work\dir with "quotes"\sub\"end\`},
			{Path: `C:\no\spaces.obj`},
		},
		ExtraFlags:            []string{`/COMMENT:hello "world"\`, ""},
		ResponseFileThreshold: 40,
	})
	if err != nil {
		t.Fatalf("PlanLink windows rsp: %v", err)
	}
	if winRsp.ResponseFile != "" || len(winRsp.Args) != 0 || winRsp.ResponseBody == "" {
		t.Fatalf("expected staging-independent rsp plan (empty ResponseFile & Args, non-empty ResponseBody), got file=%q args=%v bodyLen=%d",
			winRsp.ResponseFile, winRsp.Args, len(winRsp.ResponseBody))
	}
	if parsed := tokenizeWindowsResponseFile(winRsp.ResponseBody); !slices.Equal(parsed, winRsp.DirectArgs) {
		t.Fatalf("response file round-trip mismatch:\nbody:\n%s\ngot:  %q\nwant: %q", winRsp.ResponseBody, parsed, winRsp.DirectArgs)
	}

	// Wasm32 and Wasm64.
	w32, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm", WasmProfile: "w32", WasmInitialMemory: 1 << 20, WasmStackSize: 65536},
		Output: "app.wasm", StripDebug: true, ExportDynamic: true, KeepSymbols: []string{"_start", "alloc", "_start"},
		Inputs: []Input{{Path: "main.o"}},
	})
	if err != nil || w32.Tool != "wasm-ld" || slices.Contains(w32.Args, "-mwasm64") {
		t.Fatalf("PlanLink wasm32 unexpected: tool=%q args=%v err=%v", w32.Tool, w32.Args, err)
	}
	assertContainsAll(t, w32.Args, "--gc-sections", "--strip-debug", "--export-dynamic", "--export=_start", "--export=alloc", "--initial-memory=1048576")
	assertContainsSeq(t, w32.Args, "-z", "stack-size=65536")

	w64, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "js", GOARCH: "wasm", WasmProfile: "j64"},
		Output: "mod.wasm", BuildMode: BuildModeCShared, Strip: true, Inputs: []Input{{Path: "main.o"}},
	})
	if err != nil {
		t.Fatalf("PlanLink wasm64: %v", err)
	}
	assertContainsAll(t, w64.Args, "-mwasm64", "--gc-sections", "--no-entry", "--strip-all")

	// Embedded direct ld.lld + Embedded clang driver wrapping Target.LDFlags cleanly.
	emb, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf", Linker: "ld.lld", LinkerScript: "board.ld", LDFlags: []string{"--emit-relocs", "--gc-sections"}},
		Output: "fw.elf", Inputs: []Input{{Path: "start.o"}, {Path: "main.o"}},
	})
	if err != nil || emb.Tool != "ld.lld" || countOccurrences(emb.Args, "--gc-sections") != 1 {
		t.Fatalf("PlanLink embedded unexpected: tool=%q args=%v err=%v", emb.Tool, emb.Args, err)
	}
	assertContainsAll(t, emb.Args, "-nostdlib", "--gc-sections", "--emit-relocs")
	assertContainsSeq(t, emb.Args, "-T", "board.ld")

	embClang, err := PlanLink(Config{
		Target: &target.Spec{
			GOOS: "none", GOARCH: "riscv32",
			LDFlags: []string{"--gc-sections", "--build-id=none", "-melf32lriscv", "-T", "mcu.ld"},
		},
		Tools:  &toolchain.NativeToolchain{Clang: "/opt/llvm/bin/clang"},
		Output: "mcu.elf", Inputs: []Input{{Path: "app.o"}},
	})
	if err != nil || embClang.Tool != "/opt/llvm/bin/clang" {
		t.Fatalf("PlanLink embedded clang unexpected: tool=%q err=%v", embClang.Tool, err)
	}
	assertContainsAll(t, embClang.Args, "--target=riscv32-unknown-none-elf", "-nostdlib", "-Wl,--gc-sections", "-Wl,--build-id=none", "-Wl,-melf32lriscv")
	assertContainsSeq(t, embClang.Args, "-T", "mcu.ld")
	if countOccurrences(embClang.Args, "-Wl,--gc-sections") != 1 || slices.Contains(embClang.Args, "--gc-sections") {
		t.Fatalf("unexpected --gc-sections on embedded clang: %v", embClang.Args)
	}

	esp, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "linux", GOARCH: "arm", Triple: "xtensa-esp32-elf", BuildTags: []string{"baremetal"}, LDFlags: []string{"--gc-sections", "--build-id=none"}},
		Tools:  &toolchain.NativeToolchain{EspClang: "/opt/esp/bin/esp-clang"},
		Output: "esp.elf", LinkerScript: "esp32.ld", Inputs: []Input{{Path: "app.o"}},
	})
	if err != nil || esp.Tool != "/opt/esp/bin/esp-clang" {
		t.Fatalf("PlanLink xtensa unexpected: tool=%q err=%v", esp.Tool, err)
	}
	assertContainsAll(t, esp.Args, "--target=xtensa-esp32-elf", "-nostdlib", "-Wl,--gc-sections", "-Wl,--build-id=none")
	assertContainsSeq(t, esp.Args, "-T", "esp32.ld")

	// BuildModeCArchive.
	arPlan, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Output: "libfoo.a",
		BuildMode: BuildModeCArchive, Inputs: []Input{{Path: "a.o"}, {Path: "b.o"}},
	})
	if err != nil || arPlan.Tool != "ar" || !slices.Equal(arPlan.Args, []string{"rcs", "libfoo.a", "a.o", "b.o"}) {
		t.Fatalf("PlanLink c-archive unexpected: tool=%q args=%v err=%v", arPlan.Tool, arPlan.Args, err)
	}
	bcAr, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Output: "libbc.a",
		BuildMode: BuildModeCArchive, Inputs: []Input{{Path: "a.bc", Kind: InputBitcode}},
	})
	if err != nil || bcAr.Tool != "llvm-ar" {
		t.Fatalf("PlanLink bitcode archive unexpected: tool=%q err=%v", bcAr.Tool, err)
	}
}

func TestConfigDigestAndInputDigests(t *testing.T) {
	if got := ConfigDigest(nil); got != ([32]byte{}) {
		t.Fatalf("ConfigDigest(nil) = %x, want zero", got)
	}

	base := Config{
		Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		Tools:  &toolchain.NativeToolchain{SDKPath: "/SDK"},
		Output: "/tmp/a/app", Inputs: []Input{{Path: "a.o"}, {Path: "b.o"}},
		Frameworks: []string{"CoreFoundation", "Security"},
	}
	p1, _ := PlanLink(base)
	diffOut := base
	diffOut.Output = "/tmp/b/other"
	p2, _ := PlanLink(diffOut)
	if ConfigDigest(p1) != ConfigDigest(p2) {
		t.Fatal("ConfigDigest changed when only executable Output path changed")
	}

	// Shared libraries: output-dir-invariant for same basename, distinct for different basenames via -install_name/-soname.
	sh1, _ := PlanLink(Config{
		Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, Tools: &toolchain.NativeToolchain{SDKPath: "/SDK"},
		Output: "/tmp/dir1/liba.dylib", BuildMode: BuildModeCShared, Inputs: []Input{{Path: "a.o"}},
	})
	sh2, _ := PlanLink(Config{
		Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, Tools: &toolchain.NativeToolchain{SDKPath: "/SDK"},
		Output: "/tmp/dir2/liba.dylib", BuildMode: BuildModeCShared, Inputs: []Input{{Path: "a.o"}},
	})
	sh3, _ := PlanLink(Config{
		Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, Tools: &toolchain.NativeToolchain{SDKPath: "/SDK"},
		Output: "/tmp/dir1/libb.dylib", BuildMode: BuildModeCShared, Inputs: []Input{{Path: "a.o"}},
	})
	if ConfigDigest(sh1) != ConfigDigest(sh2) {
		t.Fatal("shared lib ConfigDigest changed when only parent directory changed")
	}
	if ConfigDigest(sh1) == ConfigDigest(sh3) {
		t.Fatal("shared lib ConfigDigest did not distinguish liba.dylib vs libb.dylib")
	}

	// ToolchainFingerprint must affect ConfigDigest.
	fpA := *p1
	fpB := *p1
	fpA.ToolchainFingerprint = sha256.Sum256([]byte("toolchain-v1"))
	fpB.ToolchainFingerprint = sha256.Sum256([]byte("toolchain-v2"))
	if ConfigDigest(&fpA) == ConfigDigest(&fpB) {
		t.Fatal("ConfigDigest ignored ToolchainFingerprint difference")
	}

	// Reordered inputs and frameworks must change ConfigDigest.
	reordered := base
	reordered.Inputs = []Input{{Path: "b.o"}, {Path: "a.o"}}
	p3, _ := PlanLink(reordered)
	if ConfigDigest(p1) == ConfigDigest(p3) {
		t.Fatal("ConfigDigest ignored input ordering change")
	}
	reorderedFw := base
	reorderedFw.Frameworks = []string{"Security", "CoreFoundation"}
	p4, _ := PlanLink(reorderedFw)
	if ConfigDigest(p1) == ConfigDigest(p4) {
		t.Fatal("ConfigDigest ignored framework ordering change")
	}

	// Windows direct vs @rsp with identical DirectArgs must share ConfigDigest.
	w1, _ := PlanLink(Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: []Input{{Path: "a.obj"}}, ResponseFileThreshold: 100000})
	w2, _ := PlanLink(Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "b.exe", Inputs: []Input{{Path: "a.obj"}}, ResponseFileThreshold: 1})
	if ConfigDigest(w1) != ConfigDigest(w2) {
		t.Fatal("Windows ConfigDigest differed between direct and @rsp plans")
	}

	// Manual Plan normalization fallback.
	m1 := &Plan{Tool: "clang", Args: []string{"-o", "/tmp/1", "a.o"}}
	m2 := &Plan{Tool: "clang", Args: []string{"-o", "/tmp/2", "a.o"}}
	if ConfigDigest(m1) != ConfigDigest(m2) {
		t.Fatal("manual Plan ConfigDigest did not normalize -o output path")
	}

	dir := t.TempDir()
	f1, f2 := filepath.Join(dir, "a.o"), filepath.Join(dir, "b.o")
	if err := os.WriteFile(f1, []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}
	d12, err := InputDigests([]Input{{Path: f1}, {Path: f2}})
	if err != nil {
		t.Fatalf("InputDigests(1,2): %v", err)
	}
	d21, err := InputDigests([]Input{{Path: f2}, {Path: f1}})
	if err != nil {
		t.Fatalf("InputDigests(2,1): %v", err)
	}
	if d12[0] != sha256.Sum256([]byte("alpha")) || d12[1] != sha256.Sum256([]byte("beta")) || slices.Equal(d12, d21) {
		t.Fatalf("unexpected InputDigests: d12=%x d21=%x", d12, d21)
	}
	if _, err := InputDigests([]Input{{Path: filepath.Join(dir, "missing.o")}}); err == nil {
		t.Fatal("expected error for missing input file")
	}
}

type countingReadSeeker struct {
	r         *bytes.Reader
	bytesRead int
	seeks     int
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.bytesRead += n
	return n, err
}

func (c *countingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	c.seeks++
	return c.r.Seek(offset, whence)
}

func TestInspectArchiveMembers(t *testing.T) {
	dir := t.TempDir()

	// GNU archive: / + /SYM64/ + // long names (including path slash) + short name + odd-size pad.
	var gnu bytes.Buffer
	gnu.WriteString("!<arch>\n")
	writeArMember(&gnu, "/", []byte{0, 0, 0, 0})
	writeArMember(&gnu, "/SYM64/", []byte{0, 0, 0, 0})
	writeArMember(&gnu, "//", []byte("very_long_gnu_object_member_name.o/\nsubdir/another_long_member.o/\n"))
	writeArMember(&gnu, "short.o/", []byte("abc"))
	writeArMember(&gnu, "/0", []byte("1234"))
	writeArMember(&gnu, "/36", []byte("z"))
	gnuPath := filepath.Join(dir, "gnu.a")
	if err := os.WriteFile(gnuPath, gnu.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := InspectArchiveMembers(gnuPath); err != nil || !slices.Equal(got, []string{"short.o", "very_long_gnu_object_member_name.o", "subdir/another_long_member.o"}) {
		t.Fatalf("GNU members = %v, err = %v", got, err)
	}

	// BSD archive: __.SYMDEF SORTED + #1/<len> NUL-padded long names + odd-size pad.
	var bsd bytes.Buffer
	bsd.WriteString("!<arch>\n")
	writeBSDMember(&bsd, "__.SYMDEF SORTED\x00\x00\x00\x00", []byte("symtab"))
	writeArMember(&bsd, "plain.o", []byte("12345"))
	writeBSDMember(&bsd, "very_long_bsd_macho_object.o\x00\x00\x00\x00", []byte("body"))
	bsdPath := filepath.Join(dir, "bsd.a")
	if err := os.WriteFile(bsdPath, bsd.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := InspectArchiveMembers(bsdPath); err != nil || !slices.Equal(got, []string{"plain.o", "very_long_bsd_macho_object.o"}) {
		t.Fatalf("BSD members = %v, err = %v", got, err)
	}

	// Verify seekable reader skips large member payloads via Seek without reading them.
	var big bytes.Buffer
	big.WriteString("!<arch>\n")
	writeArMember(&big, "one.o", bytes.Repeat([]byte{'A'}, 4097)) // odd size -> padded
	writeArMember(&big, "two.o", bytes.Repeat([]byte{'B'}, 4096))
	crs := &countingReadSeeker{r: bytes.NewReader(big.Bytes())}
	gotBig, err := parseArchiveMembers(crs, -1)
	if err != nil || !slices.Equal(gotBig, []string{"one.o", "two.o"}) {
		t.Fatalf("seekable parse = %v, err = %v", gotBig, err)
	}
	wantHeaderBytes := len(arMagic) + 2*arHeaderSize
	if crs.bytesRead != wantHeaderBytes {
		t.Fatalf("seekable archive read %d bytes, want exactly %d (magic + headers only)", crs.bytesRead, wantHeaderBytes)
	}
	if crs.seeks < 2 {
		t.Fatalf("expected payload skips via Seek, got %d seeks", crs.seeks)
	}
	// Truncated seekable archive must still fail.
	truncRS := &countingReadSeeker{r: bytes.NewReader(big.Bytes()[:len(big.Bytes())-100])}
	if _, err := parseArchiveMembers(truncRS, -1); err == nil {
		t.Fatal("expected error for truncated seekable archive")
	}
	// Non-seekable streaming reader must also work cleanly.
	gotStream, err := parseArchiveMembers(struct{ io.Reader }{bytes.NewReader(big.Bytes())}, -1)
	if err != nil || !slices.Equal(gotStream, []string{"one.o", "two.o"}) {
		t.Fatalf("streaming parse = %v, err = %v", gotStream, err)
	}

	// Empty valid archive.
	emptyPath := filepath.Join(dir, "empty.a")
	if err := os.WriteFile(emptyPath, []byte("!<arch>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := InspectArchiveMembers(emptyPath); err != nil || len(got) != 0 {
		t.Fatalf("empty archive = %v, err = %v", got, err)
	}

	// Malformed & truncated archives must return an error.
	hdr := func(name, size, trailer string) []byte {
		return []byte(fmt.Sprintf("!<arch>\n%-16s%-12d%-6d%-6d%-8o%-10s%s", name, 0, 0, 0, 0o644, size, trailer))
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"bad_magic", []byte("NOTARCH\n")},
		{"thin_archive", []byte("!<thin>\n")},
		{"truncated_hdr", []byte("!<arch>\nshort")},
		{"bad_trailer", hdr("a.o", "0", "XX")},
		{"bad_size", hdr("a.o", "abc", "`\n")},
		{"truncated_body", append(hdr("a.o", "100", "`\n"), "short"...)},
		{"bsd_len_zero", append(hdr("#1/0", "4", "`\n"), "abcd"...)},
		{"bsd_len_gt_body", append(hdr("#1/20", "4", "`\n"), "abcd"...)},
		{"gnu_no_table", hdr("/0", "0", "`\n")},
		{"gnu_bad_offset", append(append(hdr("//", "4", "`\n"), "a.o\n"...), []byte(fmt.Sprintf("%-16s%-12d%-6d%-6d%-8o%-10d`\n", "/99", 0, 0, 0, 0o644, 0))...)},
	} {
		p := filepath.Join(dir, tc.name+".a")
		if err := os.WriteFile(p, tc.data, 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := InspectArchiveMembers(p); err == nil {
			t.Errorf("malformed %s: expected error, got %v", tc.name, got)
		}
	}
}

func TestLinkFallbackArchiverErrorAndStagedRsp(t *testing.T) {
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" || runtime.GOOS == "windows" {
		t.Skip("shell-script mock tools require Unix host")
	}

	// 1. Primary archiver (llvm-ar) missing -> fallback ar runs and fails -> real fallback error surfaced.
	binDir := t.TempDir()
	mockAr := filepath.Join(binDir, "ar")
	if err := os.WriteFile(mockAr, []byte("#!/bin/sh\necho 'mock-ar: corrupt object input' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	workDir := t.TempDir()
	_, err := Link(context.Background(), Config{
		Target:    &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		Output:    filepath.Join(workDir, "libfail.a"),
		BuildMode: BuildModeCArchive,
		Inputs:    []Input{{Path: "bad.bc", Kind: InputBitcode}}, // picks llvm-ar -> missing -> falls back to ar
	})
	if err == nil {
		t.Fatal("expected fallback archiver failure, got nil")
	}
	if errors.Is(err, exec.ErrNotFound) || !strings.Contains(err.Error(), "mock-ar: corrupt object input") {
		t.Fatalf("expected surfaced fallback error, got: %v", err)
	}

	// 2. Windows @rsp staging executes private per-invocation @<tmpDir>/link.rsp and cleans it up.
	mockLld := filepath.Join(binDir, "mock-lld-link")
	script := `#!/bin/sh
set -e
rsp="${1#@}"
[ -f "$rsp" ] || { echo "missing rsp: $1" >&2; exit 2; }
out=""
while IFS= read -r line; do
  case "$line" in
    /OUT:*) out="${line#/OUT:}" ;;
    \"/OUT:*) out="${line#\"/OUT:}"; out="${out%\"}" ;;
  esac
done < "$rsp"
[ -n "$out" ] || { echo "missing /OUT in rsp" >&2; exit 3; }
printf 'PE-OK' > "$out"
`
	if err := os.WriteFile(mockLld, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	outExe := filepath.Join(workDir, "hello.exe")
	res, err := Link(context.Background(), Config{
		Target:                &target.Spec{GOOS: "windows", GOARCH: "amd64"},
		Tools:                 &toolchain.NativeToolchain{Linker: mockLld},
		Output:                outExe,
		Inputs:                []Input{{Path: "a.obj"}, {Path: "b.obj"}},
		ResponseFileThreshold: 1,
	})
	if err != nil {
		t.Fatalf("staged @rsp Link failed: %v", err)
	}
	if res.Plan.ResponseFile != "" || res.Plan.ResponseBody == "" || len(res.Plan.Args) != 0 {
		t.Fatalf("unexpected Result.Plan after @rsp link: file=%q args=%v", res.Plan.ResponseFile, res.Plan.Args)
	}
	if res.OutputDigest != sha256.Sum256([]byte("PE-OK")) || res.OutputSize != 5 {
		t.Fatalf("unexpected output digest/size: %x / %d", res.OutputDigest, res.OutputSize)
	}
	entries, _ := os.ReadDir(workDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".llgo-link-") || e.Name() == "link.rsp" {
			t.Fatalf("leaked staging/rsp file %s", e.Name())
		}
	}
}

func TestLinkHostEndToEnd(t *testing.T) {
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("host subprocess linking is unsupported on WebAssembly")
	}
	ccPath := findHostCCompiler()
	if ccPath == "" {
		t.Skip("no host clang or cc available")
	}

	dir := t.TempDir()
	compileObj := func(name, src string) string {
		cPath, oPath := filepath.Join(dir, name+".c"), filepath.Join(dir, name+".o")
		if err := os.WriteFile(cPath, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(ccPath, "-c", cPath, "-o", oPath).CombinedOutput(); err != nil {
			t.Fatalf("compile %s: %v\n%s", cPath, err, out)
		}
		return oPath
	}

	obj42 := compileObj("ret42", "int main(void) { return 42; }\n")
	obj7 := compileObj("ret7", "int main(void) { return 7; }\n")

	hostTarget := &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
	hostTools := &toolchain.NativeToolchain{Clang: ccPath}
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("ld.lld"); err != nil {
			hostTools.Linker = "bfd"
		}
	}
	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("lld-link"); err != nil {
			t.Skip("lld-link not available on Windows host")
		}
	}

	outBin := filepath.Join(dir, "app")
	if runtime.GOOS == "windows" {
		outBin += ".exe"
	}

	res1, err := Link(context.Background(), Config{
		Target: hostTarget, Tools: hostTools, Output: outBin, Inputs: []Input{{Path: obj42}},
	})
	if err != nil {
		t.Fatalf("Link(42): %v", err)
	}
	if res1.OutputSize <= 0 || res1.OutputDigest == ([32]byte{}) {
		t.Fatalf("bad output metadata: size=%d digest=%x", res1.OutputSize, res1.OutputDigest)
	}
	if code := runExitCode(t, outBin); code != 42 {
		t.Fatalf("exit code = %d, want 42", code)
	}

	// Atomic replacement updates existing binary cleanly.
	res2, err := Link(context.Background(), Config{
		Target: hostTarget, Tools: hostTools, Output: outBin, Inputs: []Input{{Path: obj7}},
	})
	if err != nil {
		t.Fatalf("Link(7) atomic replace: %v", err)
	}
	if res2.OutputDigest == res1.OutputDigest || runExitCode(t, outBin) != 7 {
		t.Fatal("atomic replacement did not update binary as expected")
	}

	// Failed link preserves existing output and cleans up temporary directory.
	if _, err := Link(context.Background(), Config{
		Target: hostTarget, Tools: hostTools, Output: outBin, Inputs: []Input{{Path: filepath.Join(dir, "nonexistent.o")}},
	}); err == nil {
		t.Fatal("expected Link failure on missing object")
	}
	if code := runExitCode(t, outBin); code != 7 {
		t.Fatalf("existing binary damaged after failed Link: exit=%d", code)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".llgo-link-") {
			t.Fatalf("leaked temp dir %s", e.Name())
		}
	}

	// On macOS, verify direct /usr/bin/ld linking (including symbolic Linker: "ld64").
	if runtime.GOOS == "darwin" {
		if sdkOut, err := exec.Command("xcrun", "--show-sdk-path").Output(); err == nil {
			if sdkPath := strings.TrimSpace(string(sdkOut)); sdkPath != "" {
				directBin := filepath.Join(dir, "direct_ld")
				dRes, err := Link(context.Background(), Config{
					Target: hostTarget, Tools: &toolchain.NativeToolchain{Linker: "ld64", SDKPath: sdkPath},
					Output: directBin, Inputs: []Input{{Path: obj42}},
				})
				if err != nil {
					t.Fatalf("direct ld64 Link: %v", err)
				}
				if dRes.Plan.Tool != "/usr/bin/ld" || runExitCode(t, directBin) != 42 {
					t.Fatalf("direct ld unexpected tool=%q", dRes.Plan.Tool)
				}
			}
		}
	}

	// BuildModeCArchive + pure-Go InspectArchiveMembers round-trip.
	if _, err := exec.LookPath("ar"); err == nil {
		longObj := compileObj("long_member_name_for_archive_check", "int helper(void) { return 1; }\n")
		arOut := filepath.Join(dir, "libtest.a")
		if _, err := Link(context.Background(), Config{
			Target: hostTarget, Output: arOut, BuildMode: BuildModeCArchive,
			Inputs: []Input{{Path: obj42}, {Path: longObj}},
		}); err != nil {
			t.Fatalf("Link(c-archive): %v", err)
		}
		members, err := InspectArchiveMembers(arOut)
		if err != nil || !slices.Equal(members, []string{"ret42.o", "long_member_name_for_archive_check.o"}) {
			t.Fatalf("archive members = %v, err = %v", members, err)
		}
	}
}

func writeArMember(buf *bytes.Buffer, name string, body []byte) {
	fmt.Fprintf(buf, "%-16s%-12d%-6d%-6d%-8o%-10d`\n", name, 0, 0, 0, 0o644, len(body))
	buf.Write(body)
	if len(body)%2 == 1 {
		buf.WriteByte('\n')
	}
}

func writeBSDMember(buf *bytes.Buffer, paddedName string, body []byte) {
	writeArMember(buf, fmt.Sprintf("#1/%d", len(paddedName)), append([]byte(paddedName), body...))
}

func findHostCCompiler() string {
	for _, name := range []string{"clang", "cc"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func runExitCode(t *testing.T, bin string) int {
	t.Helper()
	err := exec.Command(bin).Run()
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	t.Fatalf("exec %s failed: %v", bin, err)
	return -1
}

func tokenizeWindowsResponseFile(body string) []string {
	var args []string
	for i := 0; i < len(body); {
		for i < len(body) && strings.ContainsRune(" \t\n\r", rune(body[i])) {
			i++
		}
		if i >= len(body) {
			break
		}
		var cur strings.Builder
		inQuotes := false
		for i < len(body) {
			c := body[i]
			if !inQuotes && strings.ContainsRune(" \t\n\r", rune(c)) {
				break
			}
			if c == '\\' {
				bs := 0
				for i < len(body) && body[i] == '\\' {
					bs++
					i++
				}
				if i < len(body) && body[i] == '"' {
					for range bs / 2 {
						cur.WriteByte('\\')
					}
					if bs%2 == 1 {
						cur.WriteByte('"')
					} else {
						inQuotes = !inQuotes
					}
					i++
				} else {
					for range bs {
						cur.WriteByte('\\')
					}
				}
				continue
			}
			if c == '"' {
				inQuotes = !inQuotes
				i++
				continue
			}
			cur.WriteByte(c)
			i++
		}
		args = append(args, cur.String())
	}
	return args
}

func assertContainsAll(t *testing.T, args []string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !slices.Contains(args, w) {
			t.Errorf("missing expected arg %q in %v", w, args)
		}
	}
}

func assertContainsSeq(t *testing.T, args []string, seq ...string) {
	t.Helper()
	for i := 0; i+len(seq) <= len(args); i++ {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return
		}
	}
	t.Errorf("missing expected arg sequence %v in %v", seq, args)
}

func countOccurrences(args []string, target string) int {
	n := 0
	for _, a := range args {
		if a == target {
			n++
		}
	}
	return n
}
