package linker

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestToolPathHelpersCrossPlatform(t *testing.T) {
	baseCases := []struct {
		in, want string
	}{
		{"lld", "lld"},
		{"/opt/llvm/bin/ld.lld", "ld.lld"},
		{`C:\Program Files\LLVM\bin\lld-link.exe`, "lld-link.exe"},
		{`C:\LLVM\bin\clang.exe`, "clang.exe"},
		{`D:/tools/llvm-ar.exe`, "llvm-ar.exe"},
	}
	for _, tc := range baseCases {
		if got := toolBaseName(tc.in); got != tc.want {
			t.Errorf("toolBaseName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	normCases := []struct {
		name string
		in   string
		plat platformFamily
		want string
	}{
		{"unix_path_linux", "/opt/llvm/bin/lld", platformLinux, "/opt/llvm/bin/ld.lld"},
		{"unix_path_darwin", "/opt/llvm/bin/lld", platformDarwin, "/opt/llvm/bin/ld64.lld"},
		{"unix_path_wasm", "/opt/llvm/bin/lld", platformWasm, "/opt/llvm/bin/wasm-ld"},
		{"unix_path_windows", "/opt/llvm/bin/lld", platformWindows, "/opt/llvm/bin/lld-link"},
		{"win_path_windows", `C:\Program Files\LLVM\bin\lld.exe`, platformWindows, `C:\Program Files\LLVM\bin\lld-link.exe`},
		{"win_path_linux", `C:\LLVM\bin\lld.exe`, platformLinux, `C:\LLVM\bin\ld.lld.exe`},
		{"win_path_wasm", `C:\LLVM\bin\lld.exe`, platformWasm, `C:\LLVM\bin\wasm-ld.exe`},
		{"win_bare_exe", "lld.exe", platformWindows, "lld-link.exe"},
		{"darwin_ld64_symbolic", "ld64", platformDarwin, "/usr/bin/ld"},
		{"win_specific_linker_preserved", `C:\LLVM\bin\lld-link.exe`, platformWindows, `C:\LLVM\bin\lld-link.exe`},
	}
	for _, tc := range normCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeDirectLinker(tc.in, tc.plat); got != tc.want {
				t.Fatalf("normalizeDirectLinker(%q, %v) = %q, want %q", tc.in, tc.plat, got, tc.want)
			}
		})
	}

	for _, s := range []string{"lld", "ld.lld", "/usr/bin/ld.lld-22", `C:\Program Files\LLVM\bin\lld.exe`, `C:\LLVM\bin\ld.lld.exe`} {
		if !isLLDLinker(s) {
			t.Errorf("isLLDLinker(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"mold", "/usr/bin/ld.mold", `D:\tools\mold.exe`} {
		if !isMoldLinker(s) {
			t.Errorf("isMoldLinker(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"clang", "/usr/bin/clang++", `C:\Program Files\LLVM\bin\clang.exe`, `C:\LLVM\bin\clang-22.exe`} {
		if !isClangDriver(s) {
			t.Errorf("isClangDriver(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"ar", "llvm-ar", "/usr/bin/llvm-ar-22", `C:\Program Files\LLVM\bin\llvm-ar.exe`} {
		if !isArchiverTool(s) {
			t.Errorf("isArchiverTool(%q) = false, want true", s)
		}
	}
}

func TestWindowsFreestandingAndArchivePlan(t *testing.T) {
	winSpec := &target.Spec{GOOS: "windows", GOARCH: "amd64"}

	// Freestanding PE link omits kernel32.lib/bcrypt.lib and preserves Windows tool path.
	p, err := PlanLink(Config{
		Target:        winSpec,
		Tools:         &toolchain.NativeToolchain{Linker: `C:\Program Files\LLVM\bin\lld.exe`},
		Output:        `C:\out\app.exe`,
		Inputs:        []Input{{Path: `C:\out\entry.o`}},
		NoDefaultLibs: true,
		ExtraFlags:    []string{"/SUBSYSTEM:CONSOLE", "/ENTRY:llgo_win_entry", "/NODEFAULTLIB"},
	})
	if err != nil {
		t.Fatalf("PlanLink(windows freestanding): %v", err)
	}
	if p.Tool != `C:\Program Files\LLVM\bin\lld-link.exe` {
		t.Fatalf("Plan.Tool = %q, want C:\\Program Files\\LLVM\\bin\\lld-link.exe", p.Tool)
	}
	for _, forbidden := range []string{"libcmt.lib", "libvcruntime.lib", "libucrt.lib", "kernel32.lib", "bcrypt.lib"} {
		if slices.Contains(p.DirectArgs, forbidden) {
			t.Fatalf("freestanding Windows plan unexpectedly included %q: %v", forbidden, p.DirectArgs)
		}
	}
	for _, want := range []string{"/OUT:" + `C:\out\app.exe`, "/MACHINE:X64", "/SUBSYSTEM:CONSOLE", "/ENTRY:llgo_win_entry", "/NODEFAULTLIB"} {
		if !slices.Contains(p.DirectArgs, want) {
			t.Fatalf("freestanding Windows plan missing %q: %v", want, p.DirectArgs)
		}
	}

	// BuildModeCArchive on Windows defaults to llvm-ar.
	arPlan, err := PlanLink(Config{
		Target:    winSpec,
		Output:    `C:\out\libdemo.a`,
		BuildMode: BuildModeCArchive,
		Inputs:    []Input{{Path: `C:\out\a.o`}},
	})
	if err != nil {
		t.Fatalf("PlanLink(windows c-archive): %v", err)
	}
	if arPlan.Tool != "llvm-ar" {
		t.Fatalf("windows c-archive tool = %q, want llvm-ar", arPlan.Tool)
	}
}
