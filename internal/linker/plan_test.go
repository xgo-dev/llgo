package linker

import (
	"path/filepath"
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
			Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Tools: &toolchain.NativeToolchain{Linker: "lld"}, Output: "app", Inputs: in, CRTMode: CRTNone},
			"ld.lld",
		},
		{
			"linux_path_lld_direct",
			Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Tools: &toolchain.NativeToolchain{Linker: "/opt/llvm/bin/lld"}, Output: "app", Inputs: in, CRTMode: CRTNone},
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
		"-Wl,--gc-sections", "-Wl,--icf=safe",
		"-flto=thin", "-Wl,--thinlto-cache-dir=/tmp/thinlto",
		"-Wl,--export-dynamic", "-Wl,-s", "-Wl,-u,main.Entry",
		"-Wl,-rpath,$ORIGIN", "-Wl,-rpath,$ORIGIN/../lib",
		"-Wl,--build-id=none", "-Wl,-z,notext", "-static",
	)
	if slices.Contains(clangPlan.Args, "-Wl,-z,pack-relative-relocs") {
		t.Fatalf("must not unconditionally emit pack-relative-relocs: %v", clangPlan.Args)
	}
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
	if slices.Contains(direct.Args, "pack-relative-relocs") {
		t.Fatalf("must not unconditionally emit pack-relative-relocs on direct ld.lld: %v", direct.Args)
	}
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

	// Non-clang driver (e.g. /usr/bin/cc -> GCC on Linux) must omit Clang-only --target=.
	gccPlan, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		Tools:  &toolchain.NativeToolchain{Clang: "/usr/bin/cc", Linker: "bfd"},
		Output: "app", Inputs: []Input{{Path: "main.o"}},
	})
	if err != nil {
		t.Fatalf("PlanLink gcc cc: %v", err)
	}
	assertContainsAll(t, gccPlan.Args, "-fuse-ld=bfd", "-Wl,--gc-sections")
	for _, a := range gccPlan.Args {
		if strings.HasPrefix(a, "--target=") {
			t.Fatalf("non-clang driver %q must not receive Clang-only %q: %v", gccPlan.Tool, a, gccPlan.Args)
		}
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
	assertContainsAll(t, emb.Args, "--gc-sections", "--emit-relocs")
	if slices.Contains(emb.Args, "-nostdlib") {
		t.Fatalf("direct ld.lld must not receive clang-only -nostdlib: %v", emb.Args)
	}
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
	assertContainsSeq(t, esp.Args, "-T", "esp32.ld")

	espDriver, err := PlanLink(Config{
		Target: &target.Spec{
			GOOS: "none", GOARCH: "xtensa", Triple: "xtensa",
			CPU: "esp32", Features: "+bool,+clamps", BuildTags: []string{"baremetal"},
		},
		Tools:  &toolchain.NativeToolchain{EspClang: "/opt/esp/bin/esp-clang"},
		Output: "esp-driver.elf", LinkerScript: "esp32.ld", Inputs: []Input{{Path: "app.o"}},
	})
	if err != nil || espDriver.Tool != "/opt/esp/bin/esp-clang" {
		t.Fatalf("PlanLink xtensa clang driver unexpected: tool=%q err=%v", espDriver.Tool, err)
	}
	assertContainsAll(t, espDriver.Args, "--target=xtensa-esp32-elf", "-mcpu=esp32", "-mllvm", "-mattr=+bool,+clamps")
	if slices.Contains(espDriver.Args, "--target=xtensa") {
		t.Fatalf("xtensa clang driver must not receive bare --target=xtensa: %v", espDriver.Args)
	}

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

func TestPlanLinkBatch3CrossPlatformFixes(t *testing.T) {
	in := []Input{{Path: "main.o"}}

	// 1. Darwin direct /usr/bin/ld unwraps -Wl, prefixes (splitting commas) in ExtraFlags;
	// clang fallback preserves -Wl, as driver flags.
	darwinDirect, err := PlanLink(Config{
		Target:     &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		Tools:      &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
		Output:     "app",
		Inputs:     in,
		ExtraFlags: []string{"-Wl,-rpath,/opt/extra", "-Wl,-export_dynamic,-no_pie", "-L/custom"},
	})
	if err != nil {
		t.Fatalf("PlanLink darwin direct: %v", err)
	}
	if darwinDirect.Tool != "/usr/bin/ld" {
		t.Fatalf("Tool = %q, want /usr/bin/ld", darwinDirect.Tool)
	}
	assertContainsSeq(t, darwinDirect.Args, "-rpath", "/opt/extra")
	assertContainsAll(t, darwinDirect.Args, "-export_dynamic", "-no_pie", "-L/custom")
	for _, a := range darwinDirect.Args {
		if strings.HasPrefix(a, "-Wl,") {
			t.Fatalf("direct /usr/bin/ld must strip -Wl, prefix, found %q in %v", a, darwinDirect.Args)
		}
	}

	darwinClang, err := PlanLink(Config{
		Target:     &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		Output:     "app",
		Inputs:     in,
		ExtraFlags: []string{"-Wl,-rpath,/opt/extra"},
	})
	if err != nil {
		t.Fatalf("PlanLink darwin clang: %v", err)
	}
	assertContainsAll(t, darwinClang.Args, "-Wl,-rpath,/opt/extra")

	// 2. Linux with tools.Linker == "" must NOT hardcode -fuse-ld=lld or lld-only flags.
	linuxDefault, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		Tools:  &toolchain.NativeToolchain{Clang: "/usr/bin/clang"},
		Output: "app",
		Inputs: in,
	})
	if err != nil {
		t.Fatalf("PlanLink linux default: %v", err)
	}
	assertContainsAll(t, linuxDefault.Args, "-Wl,--gc-sections")
	for _, forbidden := range []string{"-fuse-ld=lld", "-Wl,--icf=safe", "-Wl,-z,pack-relative-relocs"} {
		if slices.Contains(linuxDefault.Args, forbidden) {
			t.Fatalf("linux plan with empty tools.Linker must not emit %q: %v", forbidden, linuxDefault.Args)
		}
	}

	// Explicit opt-in for pack-relative-relocs via Target.LDFlags still works.
	linuxOptIn, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64", LDFlags: []string{"-z", "pack-relative-relocs"}},
		Tools:  &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "ld.lld"},
		Output: "app",
		Inputs: in,
	})
	if err != nil {
		t.Fatalf("PlanLink linux opt-in: %v", err)
	}
	assertContainsAll(t, linuxOptIn.Args, "-fuse-ld=lld", "-Wl,--icf=safe", "-Wl,-z,pack-relative-relocs")

	// 3. Windows includes default MSVC CRT and Win32 system import libs without duplicating user libs.
	winDefaults, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"},
		Output: "app.exe",
		Inputs: in,
	})
	if err != nil {
		t.Fatalf("PlanLink windows defaults: %v", err)
	}
	assertContainsAll(t, winDefaults.Args, "libcmt.lib", "libvcruntime.lib", "libucrt.lib", "kernel32.lib", "bcrypt.lib")

	winCustomCRT, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"},
		Output: "app.exe",
		Inputs: in,
		Libs:   []string{"msvcrt.lib"},
	})
	if err != nil {
		t.Fatalf("PlanLink windows custom CRT: %v", err)
	}
	if slices.Contains(winCustomCRT.Args, "libcmt.lib") {
		t.Fatalf("custom msvcrt.lib must suppress default libcmt.lib: %v", winCustomCRT.Args)
	}
	assertContainsAll(t, winCustomCRT.Args, "msvcrt.lib", "kernel32.lib", "bcrypt.lib")

	winDedup, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"},
		Output: "app.exe",
		Inputs: in,
		Libs:   []string{"KERNEL32", `C:\sdk\bcrypt.lib`},
	})
	if err != nil {
		t.Fatalf("PlanLink windows dedup: %v", err)
	}
	if countOccurrences(winDedup.Args, "kernel32.lib") != 0 || countOccurrences(winDedup.Args, "KERNEL32.lib") != 1 {
		t.Fatalf("duplicate kernel32 import lib in %v", winDedup.Args)
	}
	if countOccurrences(winDedup.Args, "bcrypt.lib") != 0 || countOccurrences(winDedup.Args, `C:\sdk\bcrypt.lib`) != 1 {
		t.Fatalf("duplicate bcrypt import lib in %v", winDedup.Args)
	}

	// 4. Freestanding and non-MSVC (MinGW/GNU) Windows links must NOT force MSVC kernel32.lib/bcrypt.lib.
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"no_default_libs_flag", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "app.exe", Inputs: in, NoDefaultLibs: true}},
		{"extra_nodefaultlib", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "app.exe", Inputs: in, ExtraFlags: []string{"/NODEFAULTLIB"}}},
		{"freestanding_tag", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64", BuildTags: []string{"freestanding"}}, Output: "app.exe", Inputs: in}},
		{"libc_none", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64", Libc: "none"}, Output: "app.exe", Inputs: in}},
		{"mingw_gnu_triple", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-w64-windows-gnu"}, Output: "app.exe", Inputs: in}},
		{"mingw32_triple", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-w64-mingw32"}, Output: "app.exe", Inputs: in}},
	} {
		t.Run("windows_gate_"+tc.name, func(t *testing.T) {
			p, err := PlanLink(tc.cfg)
			if err != nil {
				t.Fatalf("PlanLink(%s): %v", tc.name, err)
			}
			for _, forbidden := range []string{"libcmt.lib", "libvcruntime.lib", "libucrt.lib", "kernel32.lib", "bcrypt.lib"} {
				if slices.Contains(p.Args, forbidden) {
					t.Fatalf("%s must not force MSVC %s: %v", tc.name, forbidden, p.Args)
				}
			}
		})
	}
}

func TestPlanLinkFastLinkAndLinuxMold(t *testing.T) {
	in := []Input{{Path: "main.o"}}
	linuxSpec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	mustPlan := func(cfg Config) *Plan {
		t.Helper()
		p, err := PlanLink(cfg)
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		return p
	}
	assertNoThinLTOCache := func(args []string) {
		t.Helper()
		for _, a := range args {
			if strings.Contains(a, "thinlto-cache-dir") {
				t.Fatalf("mold must not receive LLD-only flag %q: %v", a, args)
			}
		}
	}

	// 1. Linux LLD: release keeps --icf=safe; FastLink skips --icf=safe (driver & direct).
	lldRel := mustPlan(Config{Target: linuxSpec, Tools: &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "ld.lld"}, Output: "app", Inputs: in})
	assertContainsAll(t, lldRel.Args, "-fuse-ld=lld", "-Wl,--gc-sections", "-Wl,--icf=safe")
	lldFast := mustPlan(Config{Target: linuxSpec, Tools: &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "ld.lld"}, Output: "app", Inputs: in, FastLink: true})
	assertContainsAll(t, lldFast.Args, "-fuse-ld=lld", "-Wl,--gc-sections")
	if slices.Contains(lldFast.Args, "-Wl,--icf=safe") {
		t.Fatalf("FastLink must skip -Wl,--icf=safe on Linux LLD: %v", lldFast.Args)
	}
	if ConfigDigest(lldRel) == ConfigDigest(lldFast) {
		t.Fatal("ConfigDigest must distinguish FastLink=false vs FastLink=true on Linux LLD")
	}
	lldDirectFast := mustPlan(Config{Target: linuxSpec, Tools: &toolchain.NativeToolchain{Linker: "ld.lld"}, Output: "app", Inputs: in, FastLink: true, CRTMode: CRTNone})
	assertContainsAll(t, lldDirectFast.Args, "--gc-sections")
	if slices.Contains(lldDirectFast.Args, "--icf=safe") {
		t.Fatalf("FastLink must skip --icf=safe on direct ld.lld: %v", lldDirectFast.Args)
	}

	// 2. Linux mold via clang: recognizes mold, ld.mold, and full path; omits LLD-only --thinlto-cache-dir.
	for _, tc := range []struct{ linker, wantFuse string }{
		{"mold", "-fuse-ld=mold"},
		{"ld.mold", "-fuse-ld=mold"},
		{"/usr/local/bin/mold", "-fuse-ld=/usr/local/bin/mold"},
	} {
		moldRel := mustPlan(Config{
			Target: linuxSpec, Tools: &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: tc.linker},
			Output: "app", Inputs: in, LTOMode: LTOThin, LTOCacheDir: "/tmp/lto",
		})
		assertContainsAll(t, moldRel.Args, tc.wantFuse, "-Wl,--gc-sections", "-Wl,--icf=safe", "-flto=thin")
		assertNoThinLTOCache(moldRel.Args)

		moldFast := mustPlan(Config{
			Target: linuxSpec, Tools: &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: tc.linker},
			Output: "app", Inputs: in, FastLink: true,
		})
		assertContainsAll(t, moldFast.Args, tc.wantFuse, "-Wl,--gc-sections")
		if slices.Contains(moldFast.Args, "-Wl,--icf=safe") {
			t.Fatalf("FastLink must skip -Wl,--icf=safe on mold(%s): %v", tc.linker, moldFast.Args)
		}
		if ConfigDigest(moldRel) == ConfigDigest(moldFast) {
			t.Fatalf("ConfigDigest must distinguish FastLink on mold(%s)", tc.linker)
		}
	}

	// 3. Linux direct mold (Clang == ""): invokes mold/ld.mold directly without LLD-only flags.
	moldDirectRel := mustPlan(Config{
		Target: linuxSpec, Tools: &toolchain.NativeToolchain{Linker: "mold"},
		Output: "app", Inputs: in, LTOMode: LTOThin, LTOCacheDir: "/tmp/lto", CRTMode: CRTNone,
	})
	if moldDirectRel.Tool != "mold" {
		t.Fatalf("Tool = %q, want mold", moldDirectRel.Tool)
	}
	assertContainsSeq(t, moldDirectRel.Args, "-m", "elf_x86_64")
	assertContainsAll(t, moldDirectRel.Args, "--gc-sections", "--icf=safe")
	assertNoThinLTOCache(moldDirectRel.Args)

	moldDirectFast := mustPlan(Config{
		Target: linuxSpec, Tools: &toolchain.NativeToolchain{Linker: "ld.mold"},
		Output: "app", Inputs: in, FastLink: true, CRTMode: CRTNone,
	})
	if moldDirectFast.Tool != "ld.mold" || slices.Contains(moldDirectFast.Args, "--icf=safe") {
		t.Fatalf("unexpected direct ld.mold fast plan: tool=%q args=%v", moldDirectFast.Tool, moldDirectFast.Args)
	}
	assertContainsAll(t, moldDirectFast.Args, "--gc-sections")

	// 4. Windows FastLink uses /OPT:NOICF, and ConfigDigest folds FastLink on every platform.
	winFast := mustPlan(Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "app.exe", Inputs: in, FastLink: true})
	assertContainsAll(t, winFast.Args, "/OPT:REF", "/OPT:NOICF")
	if slices.Contains(winFast.Args, "/OPT:ICF") {
		t.Fatalf("Windows FastLink must omit /OPT:ICF: %v", winFast.Args)
	}
	darwinRel := mustPlan(Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, Tools: &toolchain.NativeToolchain{SDKPath: "/SDK"}, Output: "app", Inputs: in})
	darwinFast := mustPlan(Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, Tools: &toolchain.NativeToolchain{SDKPath: "/SDK"}, Output: "app", Inputs: in, FastLink: true})
	if ConfigDigest(darwinRel) == ConfigDigest(darwinFast) {
		t.Fatal("ConfigDigest must fold FastLink even when platform flags match")
	}
}
