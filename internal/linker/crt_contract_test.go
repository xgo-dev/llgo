package linker

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestCRTResolvedModeGatesFromTargetSpec(t *testing.T) {
	in := []Input{{Path: "main.o"}}

	// Comment 1: conflict gates must inspect resolved crt (including Target.CRTMode),
	// not only raw cfg.CRTMode.
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{
			"target_crt_none_explicit_libc",
			Config{
				Target: &target.Spec{GOOS: "linux", GOARCH: "amd64", CRTMode: "none"},
				Output: "a", Inputs: in, Libs: []string{"c"},
			},
		},
		{
			"target_crt_none_wl_libc",
			Config{
				Target: &target.Spec{GOOS: "linux", GOARCH: "amd64", CRTMode: "none"},
				Output: "a", Inputs: in, ExtraFlags: []string{"-Wl,-lc"},
			},
		},
		{
			"target_crt_none_target_ldflags_libc",
			Config{
				Target: &target.Spec{GOOS: "linux", GOARCH: "amd64", CRTMode: "none", LDFlags: []string{"-lc"}},
				Output: "a", Inputs: in,
			},
		},
		{
			"target_crt_none_target_ldflags_wl_libc",
			Config{
				Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64", CRTMode: "none", LDFlags: []string{"-Wl,-lSystem"}},
				Output: "a", Inputs: in,
			},
		},
		{
			"linux_target_crt_system_nostdlib",
			Config{
				Target: &target.Spec{GOOS: "linux", GOARCH: "amd64", CRTMode: "system"},
				Tools:  &toolchain.NativeToolchain{Clang: "clang"},
				Output: "a", Inputs: in, ExtraFlags: []string{"-nostdlib"},
			},
		},
		{
			"darwin_target_crt_system_nostdlib",
			Config{
				Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64", CRTMode: "system"},
				Output: "a", Inputs: in, ExtraFlags: []string{"-nostdlib"},
			},
		},
		{
			"windows_target_crt_system_nodefaultlib",
			Config{
				Target: &target.Spec{GOOS: "windows", GOARCH: "amd64", CRTMode: "system"},
				Output: "a.exe", Inputs: in, ExtraFlags: []string{"/NODEFAULTLIB"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := PlanLink(tc.cfg); err == nil {
				t.Fatalf("PlanLink(%s): expected error from resolved CRT gate, got nil", tc.name)
			}
		})
	}
}

func TestWindowsCRTNoneKeepsWin32OSImportLibs(t *testing.T) {
	in := []Input{{Path: "main.obj"}}

	// Comment 2: On desktop Windows, CRTNone omits MSVC CRT libs (libcmt/msvcrt/vcruntime/ucrt)
	// while keeping Win32 OS import libs (kernel32.lib, bcrypt.lib) needed by runtime/os_windows.go.
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{
			"explicit_crt_none",
			Config{
				Target:  &target.Spec{GOOS: "windows", GOARCH: "amd64"},
				Output:  "app.exe",
				Inputs:  in,
				CRTMode: CRTNone,
			},
		},
		{
			"target_crt_none",
			Config{
				Target: &target.Spec{GOOS: "windows", GOARCH: "amd64", CRTMode: "none"},
				Output: "app.exe",
				Inputs: in,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := PlanLink(tc.cfg)
			if err != nil {
				t.Fatalf("PlanLink(%s): %v", tc.name, err)
			}
			for _, forbid := range []string{"libcmt.lib", "libvcruntime.lib", "libucrt.lib", "msvcrt.lib", "vcruntime.lib", "ucrt.lib"} {
				if slices.Contains(p.DirectArgs, forbid) {
					t.Fatalf("%s must omit MSVC CRT %s: %v", tc.name, forbid, p.DirectArgs)
				}
			}
			for _, want := range []string{"kernel32.lib", "bcrypt.lib", "/ENTRY:main"} {
				if !slices.Contains(p.DirectArgs, want) {
					t.Fatalf("%s must keep %s: %v", tc.name, want, p.DirectArgs)
				}
			}
		})
	}

	// Comment 4: respect explicit user /ENTRY: flags without duplicating /ENTRY:main,
	// and never emit /ENTRY:main on Windows DLLs.
	for _, tc := range []struct {
		name      string
		cfg       Config
		wantEntry string
	}{
		{
			"custom_extra_entry",
			Config{
				Target:     &target.Spec{GOOS: "windows", GOARCH: "amd64"},
				Output:     "app.exe",
				Inputs:     in,
				CRTMode:    CRTNone,
				ExtraFlags: []string{"/ENTRY:CustomStart"},
			},
			"/ENTRY:CustomStart",
		},
		{
			"custom_target_entry",
			Config{
				Target:  &target.Spec{GOOS: "windows", GOARCH: "amd64", LDFlags: []string{"-entry:BoardMain"}},
				Output:  "app.exe",
				Inputs:  in,
				CRTMode: CRTNone,
			},
			"-entry:BoardMain",
		},
		{
			"dll_no_main_entry",
			Config{
				Target:    &target.Spec{GOOS: "windows", GOARCH: "amd64"},
				BuildMode: BuildModeCShared,
				Output:    "app.dll",
				Inputs:    in,
				CRTMode:   CRTNone,
			},
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := PlanLink(tc.cfg)
			if err != nil {
				t.Fatalf("PlanLink(%s): %v", tc.name, err)
			}
			if slices.Contains(p.DirectArgs, "/ENTRY:main") {
				t.Fatalf("%s must not emit default /ENTRY:main: %v", tc.name, p.DirectArgs)
			}
			if tc.wantEntry != "" && !slices.Contains(p.DirectArgs, tc.wantEntry) {
				t.Fatalf("%s missing explicit entry %s: %v", tc.name, tc.wantEntry, p.DirectArgs)
			}
		})
	}
}

func TestCRTNoneRejectsBypassFlagsAndAllowsEmbeddedLinkerScript(t *testing.T) {
	in := []Input{{Path: "main.o"}}

	// Comment 5: reject @response files, --just-symbols, and non-embedded -T/--script
	// under CRTNone so external C libraries cannot bypass the gate.
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{
			"linux_rsp_file",
			Config{
				Target:     &target.Spec{GOOS: "linux", GOARCH: "amd64"},
				Output:     "a",
				Inputs:     in,
				CRTMode:    CRTNone,
				ExtraFlags: []string{"@args.rsp"},
			},
		},
		{
			"linux_wl_rsp_file",
			Config{
				Target:     &target.Spec{GOOS: "linux", GOARCH: "amd64"},
				Output:     "a",
				Inputs:     in,
				CRTMode:    CRTNone,
				ExtraFlags: []string{"-Wl,@args.rsp"},
			},
		},
		{
			"linux_just_symbols_eq",
			Config{
				Target:     &target.Spec{GOOS: "linux", GOARCH: "amd64"},
				Output:     "a",
				Inputs:     in,
				CRTMode:    CRTNone,
				ExtraFlags: []string{"--just-symbols=libc.a"},
			},
		},
		{
			"linux_just_symbols_pair",
			Config{
				Target:     &target.Spec{GOOS: "linux", GOARCH: "amd64"},
				Output:     "a",
				Inputs:     in,
				CRTMode:    CRTNone,
				ExtraFlags: []string{"--just-symbols", "libc.a"},
			},
		},
		{
			"linux_desktop_script_flag",
			Config{
				Target:     &target.Spec{GOOS: "linux", GOARCH: "amd64"},
				Output:     "a",
				Inputs:     in,
				CRTMode:    CRTNone,
				ExtraFlags: []string{"-T", "script.ld"},
			},
		},
		{
			"linux_desktop_wl_script_flag",
			Config{
				Target:     &target.Spec{GOOS: "linux", GOARCH: "amd64"},
				Output:     "a",
				Inputs:     in,
				CRTMode:    CRTNone,
				ExtraFlags: []string{"-Wl,--script=script.ld"},
			},
		},
		{
			"embedded_rsp_file_rejected",
			Config{
				Target:     &target.Spec{GOOS: "none", GOARCH: "riscv32", Triple: "riscv32-unknown-none-elf", Libc: "none", Linker: "ld.lld"},
				Output:     "fw.elf",
				Inputs:     in,
				CRTMode:    CRTNone,
				ExtraFlags: []string{"@hidden.rsp"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := PlanLink(tc.cfg); err == nil {
				t.Fatalf("PlanLink(%s): expected CRTNone bypass rejection error, got nil", tc.name)
			}
		})
	}

	// Embedded bare-metal board linker scripts (Target.LinkerScript and embedded
	// Target.LDFlags -T) must remain allowed under CRTNone.
	embSpec := &target.Spec{
		GOOS:         "none",
		GOARCH:       "riscv32",
		Triple:       "riscv32-unknown-none-elf",
		BuildTags:    []string{"baremetal"},
		Libc:         "none",
		Linker:       "ld.lld",
		LinkerScript: "/opt/boards/qemu_rv32.ld",
		LDFlags:      []string{"-T", "/opt/boards/memory.ld"},
	}
	if _, err := PlanLink(Config{
		Target:  embSpec,
		Tools:   &toolchain.NativeToolchain{Linker: "ld.lld"},
		Output:  "fw.elf",
		Inputs:  in,
		CRTMode: CRTNone,
	}); err != nil {
		t.Fatalf("embedded CRTNone with board linker scripts must succeed, got: %v", err)
	}
}

func TestEmbeddedCRTAutoHonorsTargetLibc(t *testing.T) {
	in := []Input{{Path: "app.o"}}

	// Comment 8: Board presets declaring libc (e.g. targets/cortex-m.json with
	// build-tags: ["cortexm", "baremetal", ...] and libc: "picolibc") must
	// resolve CRTAuto to CRTSystem rather than CRTNone.
	cortexM := &target.Spec{
		GOOS:      "linux",
		GOARCH:    "arm",
		Triple:    "thumbv7em-none-eabihf",
		BuildTags: []string{"cortexm", "baremetal", "linux", "arm"},
		Libc:      "picolibc",
	}
	mode, err := ResolveCRTMode(Config{Target: cortexM, Output: "fw.elf", Inputs: in})
	if err != nil {
		t.Fatalf("ResolveCRTMode(cortex-m picolibc): %v", err)
	}
	if mode != CRTSystem {
		t.Fatalf("ResolveCRTMode(cortex-m picolibc) = %s, want system", mode)
	}
	p, err := PlanLink(Config{
		Target: cortexM,
		Tools:  &toolchain.NativeToolchain{Clang: "/opt/llvm/bin/clang"},
		Output: "fw.elf",
		Inputs: in,
	})
	if err != nil {
		t.Fatalf("PlanLink(cortex-m picolibc): %v", err)
	}
	if slices.Contains(p.Args, "-nostdlib") {
		t.Fatalf("picolibc board resolved to CRTSystem must omit -nostdlib: %v", p.Args)
	}

	// Built-in zero-libc bare-metal presets (Libc: "none") still resolve to CRTNone.
	bmNoLibc := &target.Spec{
		GOOS:      "none",
		GOARCH:    "riscv32",
		Triple:    "riscv32-unknown-none-elf",
		BuildTags: []string{"baremetal"},
		Libc:      "none",
	}
	if m, err := ResolveCRTMode(Config{Target: bmNoLibc, Output: "fw.elf", Inputs: in}); err != nil || m != CRTNone {
		t.Fatalf("ResolveCRTMode(riscv32 Libc=none) = (%s, %v), want (none, nil)", m, err)
	}
}

func TestHasExternalCLibFlags(t *testing.T) {
	// Comment 3: Unwrap -Wl, tokens and classify absolute Unix paths by extension,
	// while ignoring Windows slash flags.
	for _, tc := range []struct {
		flags []string
		want  bool
	}{
		{[]string{"-Wl,-lc"}, true},
		{[]string{"-Wl,--as-needed,-lm"}, true},
		{[]string{"/usr/lib/libfoo.a"}, true},
		{[]string{"/usr/lib/x86_64-linux-gnu/libc.so.6"}, true},
		{[]string{"/opt/obj/helper.o"}, true},
		{[]string{"-l", "z"}, true},
		{[]string{"/DEFAULTLIB:foo.lib"}, true},
		{[]string{"@args.rsp"}, true},
		{[]string{"-Wl,@args.rsp"}, true},
		{[]string{"--just-symbols=libc.a"}, true},
		{[]string{"--just-symbols", "libc.a"}, true},
		{[]string{"-Wl,-rpath,@loader_path"}, false},
		{[]string{"/OPT:REF", "/SUBSYSTEM:CONSOLE", "-Wl,--build-id=none"}, false},
		{[]string{"-T", "/path/to/board.ld"}, false},
	} {
		if got := HasExternalCLibFlags(tc.flags); got != tc.want {
			t.Errorf("HasExternalCLibFlags(%v) = %v, want %v", tc.flags, got, tc.want)
		}
	}
}

func TestLinuxDriverPlanLinksLibmAsNeeded(t *testing.T) {
	in := []Input{{Path: "main.o"}}
	linuxSpec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	tools := &toolchain.NativeToolchain{Clang: "/usr/bin/clang"}

	for _, tc := range []struct {
		name           string
		cfg            Config
		wantLibm       bool
		wantLibpthread bool
		wantForceU     bool
		wantDirectU    bool
		forbidFlags    []string
	}{
		{"crt_system_exe", Config{Target: linuxSpec, Tools: tools, Output: "app", Inputs: in, CRTMode: CRTSystem}, true, true, false, false, nil},
		{"crt_host_shared", Config{Target: linuxSpec, Tools: tools, Output: "libapp.so", BuildMode: BuildModeCShared, Inputs: in}, true, true, false, false, nil},
		{"crt_system_static_purego", Config{Target: linuxSpec, Tools: tools, Output: "app", Inputs: in, CRTMode: CRTSystem, ExtraFlags: []string{"-static"}}, true, true, false, false, nil},
		{"crt_system_static_cgo", Config{Target: linuxSpec, Tools: tools, Output: "app", Inputs: in, CRTMode: CRTSystem, HasCInterop: true, ExtraFlags: []string{"-static"}}, true, true, true, false, nil},
		{"crt_system_double_dash_static_cgo", Config{Target: linuxSpec, Tools: tools, Output: "app", Inputs: in, CRTMode: CRTSystem, HasCInterop: true, ExtraFlags: []string{"--static"}}, true, true, true, false, nil},
		{"crt_system_wl_static_cgo", Config{Target: linuxSpec, Tools: tools, Output: "app", Inputs: in, CRTMode: CRTSystem, HasCInterop: true, ExtraFlags: []string{"-Wl,--as-needed,--static"}}, true, true, true, false, nil},
		{"crt_system_target_static_pie_cgo", Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64", LDFlags: []string{"-static-pie"}}, Tools: tools, Output: "app", Inputs: in, CRTMode: CRTSystem, HasCInterop: true}, true, true, true, false, []string{"-Wl,-static-pie"}},
		{"direct_lld_static_cgo", Config{Target: linuxSpec, Tools: &toolchain.NativeToolchain{Linker: "ld.lld"}, Output: "app", Inputs: []Input{{Path: "/usr/lib/crt1.o"}, {Path: "main.o"}}, CRTMode: CRTSystem, HasCInterop: true, ExtraFlags: []string{"-static"}}, false, false, false, true, nil},
		{"crt_none_freestanding", Config{Target: linuxSpec, Tools: tools, Output: "app", Inputs: in, CRTMode: CRTNone}, false, false, false, false, nil},
		{"direct_lld_crt_none", Config{Target: linuxSpec, Tools: &toolchain.NativeToolchain{Linker: "ld.lld"}, Output: "app", Inputs: in, CRTMode: CRTNone}, false, false, false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := PlanLink(tc.cfg)
			if err != nil {
				t.Fatalf("PlanLink(%s): %v", tc.name, err)
			}
			hasLM := slices.Contains(p.Args, "-lm")
			if hasLM != tc.wantLibm {
				t.Fatalf("PlanLink(%s) has -lm = %v, want %v (args=%v)", tc.name, hasLM, tc.wantLibm, p.Args)
			}
			hasLPthread := slices.Contains(p.Args, "-lpthread")
			if hasLPthread != tc.wantLibpthread {
				t.Fatalf("PlanLink(%s) has -lpthread = %v, want %v (args=%v)", tc.name, hasLPthread, tc.wantLibpthread, p.Args)
			}
			if tc.wantLibm && (!slices.Contains(p.Args, "-Wl,--as-needed") || !slices.Contains(p.Args, "-Wl,--no-as-needed")) {
				t.Fatalf("PlanLink(%s) must bracket -lm with --as-needed/--no-as-needed: %v", tc.name, p.Args)
			}
			hasForceU := slices.Contains(p.Args, "-Wl,-u,pthread_create") && slices.Contains(p.Args, "-Wl,-u,pthread_attr_setstacksize")
			if hasForceU != tc.wantForceU {
				t.Fatalf("PlanLink(%s) has -Wl,-u,pthread_* = %v, want %v (args=%v)", tc.name, hasForceU, tc.wantForceU, p.Args)
			}
			hasDirectU := false
			for i := 0; i+1 < len(p.Args); i++ {
				if p.Args[i] == "-u" && p.Args[i+1] == "pthread_create" {
					hasDirectU = true
					break
				}
			}
			if hasDirectU != tc.wantDirectU {
				t.Fatalf("PlanLink(%s) has direct -u pthread_create = %v, want %v (args=%v)", tc.name, hasDirectU, tc.wantDirectU, p.Args)
			}
			for _, forbid := range tc.forbidFlags {
				if slices.Contains(p.Args, forbid) {
					t.Fatalf("PlanLink(%s) unexpectedly emitted %q: %v", tc.name, forbid, p.Args)
				}
			}
		})
	}
}
